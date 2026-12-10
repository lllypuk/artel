package app_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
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

func TestACPWorkerInterruptedSubmissionAndUnsupportedProfile(t *testing.T) {
	ctl := filepath.Join(t.TempDir(), "artelctl")
	// #nosec G204 -- Only build this repository's CLI to the private fixture directory.
	if out, err := exec.CommandContext(t.Context(), "go", "build", "-o", ctl, "../../cmd/artelctl").CombinedOutput(); err != nil {
		t.Fatal(err, string(out))
	}
	for _, mode := range []string{"interrupt-result", "substitute", "deadline"} {
		t.Run(mode, func(t *testing.T) { exerciseWorker(t, mode, ctl) })
	}
}

func exerciseWorker(t *testing.T, mode, cli string) {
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
	defer server.Close()
	w := app.ACPWorkers{Config: acp.Config{Artelctl: cli, TurnTimeoutSeconds: 30, Projects: map[string]acp.Project{p.ID: {Coordinator: coord, Developer: dev}}}, Database: f.s, Paths: local.Paths{DataDir: filepath.Dir(f.path), TokenFile: filepath.Join(t.TempDir(), "owner.token")}, OwnerToken: owner, Endpoint: server.URL}
	if mode == "deadline" {
		w.Config.TurnTimeoutSeconds = 2
	}
	action := store.RequestTarget{Actor: domain.RequestOwner, Action: "create"}
	created, err := f.s.MutateRequest(t.Context(), action, uuid.NewString(), store.RequestInput{ProjectID: p.ID, Goal: "write a verified local fixture"})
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
	_, err := f.s.Apply(t.Context(), store.Mutation{Key: uuid.NewString()}, func(*store.Snapshot) (store.Result, *store.Event, error) {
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
	action.Action, action.RequestID = "create", ""
	_, err = f.s.MutateRequest(t.Context(), action, uuid.NewString(), store.RequestInput{ProjectID: p.ID, Goal: "serve another request after the timeout"})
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
	if _, e := os.Stat(filepath.Join(p.RootPath, "fixture-turns")); !os.IsNotExist(e) {
		t.Fatal("profile substitution prompted")
	}
}
