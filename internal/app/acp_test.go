package app_test

import (
	"context"
	"encoding/json"
	"errors"
	"math"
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
	if out, err := exec.CommandContext(t.Context(), "go", "build", "-o", ctl, "../../cmd/artelctl").CombinedOutput(); err != nil {
		t.Fatal(err, string(out))
	}
	return ctl
}

func TestACPWorkerInterruptedSubmissionAndUnsupportedProfile(t *testing.T) {
	ctl := buildFixtureCLI(t)
	for _, mode := range []string{"interrupt-result", "substitute", "deadline"} {
		t.Run(mode, func(t *testing.T) { exerciseWorker(t, mode, ctl) })
	}
}

func setupACPWorker(t *testing.T, mode, cli string) (*fixture, domain.Project, acp.Profile, acp.Profile, string, app.ACPWorkers) {
	t.Helper()
	f := setup(t)
	p := f.project()
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal(err)
	}
	script, err := filepath.Abs("../acp/testdata/agent.py")
	if err != nil {
		t.Fatal(err)
	}
	repo := exec.CommandContext(t.Context(), "git", "init", "-q")
	repo.Dir = p.RootPath
	repo.Env = []string{"HOME=" + t.TempDir(), "PATH=/usr/bin:/bin", "GIT_CONFIG_NOSYSTEM=1"}
	if out, e := repo.CombinedOutput(); e != nil {
		t.Fatal(e, string(out))
	}
	coord := acp.Profile{Command: []string{python, script, mode}, Home: t.TempDir(), Model: "gpt-6.2-astra", Level: &acp.Level{ID: "reasoning_effort", Value: "high"}}
	dev := acp.Profile{Command: []string{python, script, mode}, Home: t.TempDir(), Model: "gemini-pro-orchestrator-neon"}
	const owner = "private-fixture-owner"
	t.Setenv("ARTEL_OWNER_TOKEN", owner)
	server := httptest.NewUnstartedServer(nil)
	server.Config.Handler = api.Protect(owner, server.Listener.Addr().String(), api.New(t.Context(), f.s))
	server.Start()
	t.Cleanup(server.Close)
	w := app.ACPWorkers{Config: acp.Config{Artelctl: cli, TurnTimeoutSeconds: 30, Projects: map[string]acp.Project{p.ID: {Coordinator: coord, Developer: dev}}}, Database: f.s, Paths: local.Paths{DataDir: filepath.Dir(f.path), TokenFile: filepath.Join(t.TempDir(), "owner.token")}, OwnerToken: owner, Endpoint: server.URL}
	return f, p, coord, dev, owner, w
}

func exerciseWorker(t *testing.T, mode, cli string) {
	f, p, coord, dev, owner, w := setupACPWorker(t, mode, cli)
	if mode == "deadline" {
		w.Config.TurnTimeoutSeconds = 2
	}
	action := store.RequestTarget{Actor: domain.RequestOwner, Action: "create"}
	created, err := f.s.MutateRequest(t.Context(), action, uuid.NewV4().String(), store.RequestInput{ProjectID: p.ID, Goal: "write a verified local fixture"})
	if err != nil {
		t.Fatal(err)
	}
	action.RequestID = decode[domain.Request](t, created).ID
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
		checkSetupDeadline(t, f, p, action)
		return
	}
	if mode == "substitute" {
		checkUnavailableModel(t, f, p, action)
		return
	}
	acpEventually(t, func() bool { _, e := os.Stat(filepath.Join(p.RootPath, "result-handed-off")); return e == nil })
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
	verifyInterruptedTurns(t, f.s, action.RequestID, cardID, p.RootPath, coord.Home, dev.Home, owner)
	data, e := os.ReadFile(filepath.Join(p.RootPath, "fixture-turns")) // #nosec G304 -- Temp repository fixture.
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
}

func checkSetupDeadline(t *testing.T, f *fixture, p domain.Project, action store.RequestTarget) {
	t.Helper()
	acpEventually(t, func() bool { _, e := os.Stat(filepath.Join(p.RootPath, "setting-profile")); return e == nil })
	// Hold the store's single connection across the setup deadline, after
	// the adapter has negotiated its profile and can send its last reply.
	_, err := f.s.Apply(t.Context(), store.Mutation{Key: uuid.NewV4().String()}, func(*store.Snapshot) (store.Result, *store.Event, error) {
		if e := os.WriteFile(filepath.Join(p.RootPath, "continue-setup"), nil, 0o600); e != nil {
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
	_, err = f.s.MutateRequest(t.Context(), action, uuid.NewV4().String(), store.RequestInput{ProjectID: p.ID, Goal: "serve another request after the timeout"})
	if err != nil {
		t.Fatal(err)
	}
	acpEventually(t, func() bool { _, e := os.Stat(filepath.Join(p.RootPath, "fixture-turns")); return e == nil })
}

func checkUnavailableModel(t *testing.T, f *fixture, p domain.Project, action store.RequestTarget) {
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
	if _, e := os.Stat(filepath.Join(p.RootPath, "fixture-turns")); !os.IsNotExist(e) {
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
	f, p, coord, dev, owner, w := setupACPWorker(t, "pilot-usage", cli)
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
	turns := waitForClosedTurns(t, f.s, reqID, 5)
	assertNoTurnSecrets(t, turns, p.RootPath, coord.Home, dev.Home, owner)
	assertCoordinatorUsageTurns(t, turns)
	assertDeveloperUsageTurns(t, turns)
}
