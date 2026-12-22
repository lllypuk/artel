package api

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/acp"
	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/store"
)

func TestManagedGoalOwnerScope(t *testing.T) {
	f := workAPI{t: t, path: privateDBPath(t), owner: app.RequestCredential{Token: "test-epic-owner"}}
	f.reopen()
	t.Cleanup(func() { _ = f.store.Close() })
	project, _, _ := gitEventProject(t, f.store)
	path := "/acp/v1/projects/" + project + "/epic-goals"
	brief := strings.Repeat("я", 8192)
	f.call(f.owner, "POST", path, uuid.NewV4().String(), map[string]string{"brief": brief + "я"}, 400)
	goal := workDecode[domain.EpicGoal](t, f.call(f.owner, "POST", path, uuid.NewV4().String(), map[string]string{"brief": brief}, 200))
	if goal.Brief != brief {
		t.Fatal("multi-byte brief truncated")
	}
	f.call(f.owner, "GET", path+"/"+goal.ID+"?after=bad", "", nil, 400)
	path += "/" + goal.ID
	proposal := map[string]any{"expected_version": 0, "goal": "deny", "boundaries": []string{"local"},
		"criteria":       []domain.EpicGoalCriterion{{ID: "deny", Description: "old session", Required: true, Check: "request denied"}},
		"delivery_scope": []domain.EpicGoalDeliveryItem{{Key: "roles", Title: "roles", CriteriaIDs: []string{"deny"}}}}
	proposal["verified"] = true
	f.call(f.owner, "POST", path+"/proposals", uuid.NewV4().String(), proposal, 400)
	delete(proposal, "verified")
	f.call(f.owner, "POST", path+"/proposals", uuid.NewV4().String(), proposal, 200)
	key := uuid.NewV4().String()
	decision := map[string]any{"expected_version": 1, "decision": "approved"}
	approved := workDecode[domain.EpicGoalDecision](t, f.call(f.owner, "POST", path+"/decisions", key, decision, 200))
	id := approved.Requests[0].RequestID
	_, grant := claimRunningAPIGrant(t, &f, project, id, domain.Coordinator, "implementation")
	f.call(grant, "POST", path+"/decisions", key, decision, 401)
	f.call(grant, "POST", path+"/proposals", uuid.NewV4().String(), proposal, 401)
	f.call(grant, "GET", path, "", nil, 401)
	req := workDecode[domain.Request](t, f.call(grant, "GET", "/acp/v1/requests/"+id, "", nil, 200))
	if req.EpicWork == nil || req.EpicWork.Version != 1 || req.EpicWork.Criteria[0].Check != "request denied" {
		t.Fatal("effective conditions unavailable to participant")
	}
}

func configureResearchAPIHandler(t *testing.T, f *workAPI, projectID string, acpLoaded bool, probe func() error) {
	t.Helper()
	configureResearchAPIHandlerWithMode(t, f, projectID, acpLoaded, &acp.ResearchConfig{Mode: acp.ResearchLandlock}, probe)
}

func configureResearchAPIHandlerWithMode(t *testing.T, f *workAPI, projectID string, acpLoaded bool, research *acp.ResearchConfig, probe func() error) {
	t.Helper()
	configureResearchAPIHandlerWithPaths(t, f, projectID, acpLoaded, research, probe, local.Paths{DataDir: filepath.Dir(f.path)}, "/usr/bin/true")
}

func configureResearchAPIHandlerWithPaths(t *testing.T, f *workAPI, projectID string, acpLoaded bool, research *acp.ResearchConfig, probe func() error, paths local.Paths, cli string) {
	t.Helper()
	configureResearchAPIHandlerWithProbes(t, f, projectID, acpLoaded, research, func() error { return nil }, probe, paths, cli)
}

func withResearchSupervisionProbe(fn func() error) Option {
	return func(c *serverConfig) {
		c.researchSupervisionProbe = fn
	}
}

func configureResearchAPIHandlerWithProbes(t *testing.T, f *workAPI, projectID string, acpLoaded bool, research *acp.ResearchConfig, probeSupervision, probeIsolation func() error, paths local.Paths, cli string) {
	t.Helper()
	instance, err := f.store.RequestInstance(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var cfg acp.Config
	if acpLoaded {
		coordHome := t.TempDir()
		devHome := t.TempDir()
		cfg = acp.Config{
			Artelctl: cli,
			Projects: map[string]acp.Project{
				projectID: {
					Research:    research,
					Coordinator: acp.Profile{Command: []string{"/usr/bin/true"}, Home: coordHome, Model: "coord-model"},
					Developer:   acp.Profile{Command: []string{"/usr/bin/true"}, Home: devHome, Model: "dev-model"},
				},
			},
		}
	}
	readiness := app.NewProjectReadiness(f.store, paths, instance, acpLoaded, cfg)
	workspaces := app.NewRequestWorkspaces(f.store, paths.DataDir, app.WorkspaceForbiddenRoots(paths, instance, cfg)...)
	opts := []Option{
		WithRequestWorkspaces(workspaces),
		WithProjectReadiness(readiness),
		WithResearchIsolationProbe(probeIsolation),
	}
	if probeSupervision != nil {
		opts = append(opts, withResearchSupervisionProbe(probeSupervision))
	}
	f.handler = protectWorkFixture(t, f.store, f.owner.Token, "127.0.0.1:7331", New(t.Context(), f.store, opts...))
}

func TestEpicGoalResearchRejectsProjectOverlappingOwnerPath(t *testing.T) {
	f := workAPI{t: t, path: privateDBPath(t), owner: app.RequestCredential{Token: uuid.NewV4().String()}}
	f.reopen()
	t.Cleanup(func() { _ = f.store.Close() })
	project, root, _ := gitEventProject(t, f.store)
	paths := local.Paths{DataDir: filepath.Dir(f.path), TokenFile: filepath.Join(root, "synthetic-owner.token")}
	var probes atomic.Int32
	configureResearchAPIHandlerWithPaths(t, &f, project, true, &acp.ResearchConfig{Mode: acp.ResearchLandlock}, func() error {
		probes.Add(1)
		return nil
	}, paths, "/usr/bin/true")
	goals := "/acp/v1/projects/" + project + "/epic-goals"
	goal := workDecode[domain.EpicGoal](t, f.call(f.owner, http.MethodPost, goals, uuid.NewV4().String(), map[string]string{"brief": "Protected owner path"}, 200))
	f.call(f.owner, http.MethodPost, goals+"/"+goal.ID+"/research", uuid.NewV4().String(), map[string]int{"expected_version": 0}, 409)
	view, err := f.store.ReadEpicGoal(t.Context(), project, goal.ID)
	if err != nil || view.Research != nil || probes.Load() != 0 {
		t.Fatalf("unsafe project reached isolation preflight or enqueue: %+v, %v, probes=%d", view.Research, err, probes.Load())
	}
}

func TestEpicGoalResearchHTTPNativeDefault(t *testing.T) {
	f := workAPI{t: t, path: privateDBPath(t), owner: app.RequestCredential{Token: uuid.NewV4().String()}}
	f.reopen()
	t.Cleanup(func() { _ = f.store.Close() })
	project, root, head := gitEventProject(t, f.store)
	var probes atomic.Int32
	landlockUnavailable := func() error {
		probes.Add(1)
		return acp.ErrIsolationUnavailable
	}
	configureResearchAPIHandlerWithMode(t, &f, project, true, nil, landlockUnavailable)
	assertManualProposeWorksWhenResearchUnavailable(t, &f, project, root)
	home := filepath.Join(t.TempDir(), "home")
	if err := local.EnsurePrivateDir(home); err != nil {
		t.Fatal(err)
	}
	policy := filepath.Join(home, "policy.toml")
	if err := local.WritePrivateFile(policy, []byte("synthetic research policy"), false); err != nil {
		t.Fatal(err)
	}
	cli := filepath.Join(root, "build", "bin", "artelctl")
	if err := os.MkdirAll(filepath.Dir(cli), 0o700); err != nil {
		t.Fatal(err)
	}
	// #nosec G306,G703 -- Executable test fixture in a temporary project.
	if err := os.WriteFile(cli, []byte("#!/bin/sh\nexit 42\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	paths := local.Paths{DataDir: filepath.Dir(f.path)}
	nativeCfg := &acp.ResearchConfig{
		TrustedAdapter: true,
		Profile:        &acp.Profile{Command: []string{"/usr/bin/python3"}, Home: home, Model: "fake-model"},
		SandboxOption:  &acp.Option{ID: "mode", Value: "native-safe"},
		PolicyFile:     policy,
	}
	var supProbes atomic.Int32
	supervisionOK := func() error { supProbes.Add(1); return nil }
	supervisionUnavailable := func() error { supProbes.Add(1); return acp.ErrResearchSupervisionUnavailable }
	isolationOK := func() error { probes.Add(1); return nil }

	configureResearchAPIHandlerWithProbes(t, &f, project, true, nativeCfg, supervisionOK, landlockUnavailable, paths, cli)
	goals := "/acp/v1/projects/" + project + "/epic-goals"
	goal := workDecode[domain.EpicGoal](t, f.call(f.owner, http.MethodPost, goals, uuid.NewV4().String(), map[string]string{"brief": "Native enqueue"}, 200))
	nativeKey := uuid.NewV4().String()
	attempt := workDecode[domain.EpicResearchAttempt](t, f.call(f.owner, http.MethodPost, goals+"/"+goal.ID+"/research",
		nativeKey, map[string]int{"expected_version": 0}, 200))
	if attempt.State != domain.EpicResearchQueued || attempt.BaseSHA != head || probes.Load() != 0 || supProbes.Load() != 1 {
		t.Fatalf("native enqueue depended on Landlock or skipped supervision: %+v, iso=%d sup=%d", attempt, probes.Load(), supProbes.Load())
	}

	// Exact replay succeeds even after supervision is lost, without invoking probes.
	supProbes.Store(0)
	probes.Store(0)
	configureResearchAPIHandlerWithProbes(t, &f, project, true, nativeCfg, supervisionUnavailable, landlockUnavailable, paths, cli)
	replayedNative := workDecode[domain.EpicResearchAttempt](t, f.call(f.owner, http.MethodPost, goals+"/"+goal.ID+"/research",
		nativeKey, map[string]int{"expected_version": 0}, 200))
	if replayedNative != attempt || supProbes.Load() != 0 || probes.Load() != 0 {
		t.Fatalf("native replay changed receipt or called probes: got=%+v want=%+v sup=%d iso=%d", replayedNative, attempt, supProbes.Load(), probes.Load())
	}

	// Native without supervision rejects new enqueue (409) without creating an attempt; manual propose stays available.
	configureResearchAPIHandlerWithProbes(t, &f, project, true, nativeCfg, supervisionUnavailable, isolationOK, paths, cli)
	assertManualProposeWorksWhenResearchUnavailable(t, &f, project, root)

	// Landlock with both supervision and isolation succeeds, and exact replay survives supervision loss.
	supProbes.Store(0)
	probes.Store(0)
	landlockCfg := &acp.ResearchConfig{Mode: acp.ResearchLandlock}
	configureResearchAPIHandlerWithProbes(t, &f, project, true, landlockCfg, supervisionOK, isolationOK, paths, cli)
	goal = workDecode[domain.EpicGoal](t, f.call(f.owner, http.MethodPost, goals, uuid.NewV4().String(), map[string]string{"brief": "Landlock enqueue"}, 200))
	landlockKey := uuid.NewV4().String()
	attempt = workDecode[domain.EpicResearchAttempt](t, f.call(f.owner, http.MethodPost, goals+"/"+goal.ID+"/research",
		landlockKey, map[string]int{"expected_version": 0}, 200))
	if attempt.State != domain.EpicResearchQueued || attempt.BaseSHA != head || supProbes.Load() != 1 || probes.Load() != 1 {
		t.Fatalf("unexpected Landlock enqueue: %+v, sup=%d iso=%d", attempt, supProbes.Load(), probes.Load())
	}

	supProbes.Store(0)
	probes.Store(0)
	configureResearchAPIHandlerWithProbes(t, &f, project, true, landlockCfg, supervisionUnavailable, isolationOK, paths, cli)
	replayedLandlock := workDecode[domain.EpicResearchAttempt](t, f.call(f.owner, http.MethodPost, goals+"/"+goal.ID+"/research",
		landlockKey, map[string]int{"expected_version": 0}, 200))
	if replayedLandlock != attempt || supProbes.Load() != 0 || probes.Load() != 0 {
		t.Fatalf("landlock replay changed receipt or called probes: got=%+v want=%+v sup=%d iso=%d", replayedLandlock, attempt, supProbes.Load(), probes.Load())
	}

	// Landlock without supervision (even when isolation is available) rejects new enqueue (409) without creating an attempt.
	assertManualProposeWorksWhenResearchUnavailable(t, &f, project, root)

	// Landlock with supervision but without isolation rejects new enqueue (409) without falling back to native.
	configureResearchAPIHandlerWithProbes(t, &f, project, true, landlockCfg, supervisionOK, landlockUnavailable, paths, cli)
	assertManualProposeWorksWhenResearchUnavailable(t, &f, project, root)
}

func assertResearchValidationErrors(t *testing.T, f *workAPI, project, otherProject, goalID string) {
	t.Helper()
	researchPath := "/acp/v1/projects/" + project + "/epic-goals/" + goalID + "/research"
	for _, body := range []map[string]any{
		{},
		{"expected_version": -1},
		{"expected_version": 0, "base_sha": strings.Repeat("a", 40)},
		{"expected_version": 0, "state": "proposed"},
		{"expected_version": 0, "command": []string{"/bin/sh"}},
	} {
		f.call(f.owner, http.MethodPost, researchPath, uuid.NewV4().String(), body, 400)
	}
	foreignPath := "/acp/v1/projects/" + otherProject + "/epic-goals/" + goalID + "/research"
	f.call(f.owner, http.MethodPost, foreignPath, uuid.NewV4().String(), map[string]any{"expected_version": 0}, 403)
}

func assertManualProposeWorksWhenResearchUnavailable(t *testing.T, f *workAPI, project, rootDir string) {
	t.Helper()
	goalsPath := "/acp/v1/projects/" + project + "/epic-goals"
	goal := workDecode[domain.EpicGoal](t, f.call(f.owner, http.MethodPost, goalsPath, uuid.NewV4().String(), map[string]string{"brief": "Manual fallback goal"}, 200))
	raw := f.call(f.owner, http.MethodPost, goalsPath+"/"+goal.ID+"/research", uuid.NewV4().String(), map[string]any{"expected_version": 0}, 409)
	if strings.Contains(string(raw), rootDir) || strings.Contains(string(raw), f.path) {
		t.Fatalf("error leaked host path: %s", raw)
	}
	view := workDecode[domain.EpicGoalView](t, f.call(f.owner, http.MethodGet, goalsPath+"/"+goal.ID, "", nil, 200))
	if view.Research != nil {
		t.Fatalf("rejected research created an attempt: %+v", view.Research)
	}
	proposal := map[string]any{
		"expected_version": 0,
		"goal":             "Manual fallback v1",
		"boundaries":       []string{"local"},
		"criteria":         []domain.EpicGoalCriterion{{ID: "c1", Description: "d", Required: true, Check: "test"}},
		"delivery_scope":   []domain.EpicGoalDeliveryItem{{Key: "item-1", Title: "Item 1", CriteriaIDs: []string{"c1"}}},
	}
	f.call(f.owner, http.MethodPost, goalsPath+"/"+goal.ID+"/proposals", uuid.NewV4().String(), proposal, 200)
}

// TestEpicGoalResearchHTTPAuthReplayIsolationAndValidation verifies owner-only
// auth before receipt lookup, exact replay before Git/isolation/ACP checks
// across HEAD shifts and restarts, strict input validation, foreign project
// rejection, isolation/ACP fail-closed behavior with intact manual propose,
// and conflict on busy goal or stale version.
func TestEpicGoalResearchHTTPAuthReplayIsolationAndValidation(t *testing.T) {
	f := workAPI{t: t, path: privateDBPath(t), owner: app.RequestCredential{Token: uuid.NewV4().String()}}
	f.reopen()
	t.Cleanup(func() { _ = f.store.Close() })
	project, rootDir, head1 := gitEventProject(t, f.store)
	otherProject, _, _ := gitEventProject(t, f.store)

	// 1. ACP unavailable -> research rejected 409, manual propose still works.
	configureResearchAPIHandler(t, &f, project, false, func() error { return nil })
	assertManualProposeWorksWhenResearchUnavailable(t, &f, project, rootDir)

	// 2. Isolation unavailable -> research rejected 409, manual propose still works.
	configureResearchAPIHandler(t, &f, project, true, func() error { return acp.ErrIsolationUnavailable })
	assertManualProposeWorksWhenResearchUnavailable(t, &f, project, rootDir)

	// 3. Valid coordinator + isolation: validate inputs, enqueue, then replay after env changes.
	var probeCalls atomic.Int32
	configureResearchAPIHandler(t, &f, project, true, func() error {
		probeCalls.Add(1)
		return nil
	})
	goalsPath := "/acp/v1/projects/" + project + "/epic-goals"
	goal := workDecode[domain.EpicGoal](t, f.call(f.owner, http.MethodPost, goalsPath, uuid.NewV4().String(), map[string]string{"brief": "Queued research brief"}, 200))
	assertResearchValidationErrors(t, &f, project, otherProject, goal.ID)

	key := uuid.NewV4().String()
	researchPath := goalsPath + "/" + goal.ID + "/research"
	enqueued := workDecode[domain.EpicResearchAttempt](t, f.call(f.owner, http.MethodPost, researchPath, key, map[string]any{"expected_version": 0}, 200))
	if enqueued.State != domain.EpicResearchQueued || enqueued.BaseSHA != head1 || enqueued.ExpectedVersion != 0 {
		t.Fatalf("unexpected enqueued research: %+v want sha=%s", enqueued, head1)
	}
	view := workDecode[domain.EpicGoalView](t, f.call(f.owner, http.MethodGet, goalsPath+"/"+goal.ID, "", nil, 200))
	if view.Research == nil || view.Research.AttemptID != enqueued.AttemptID || view.Research.BaseSHA != head1 {
		t.Fatalf("show view missing research attempt: %+v", view.Research)
	}
	// Busy goal rejects a second key with 409.
	f.call(f.owner, http.MethodPost, researchPath, uuid.NewV4().String(), map[string]any{"expected_version": 0}, 409)

	// Shift HEAD, disable ACP and break isolation: exact replay must still return original receipt without calling probe.
	commitWorktreeFile(t, rootDir, "advance.txt", "v2\n", "advance")
	probeCalls.Store(0)
	configureResearchAPIHandler(t, &f, project, false, func() error {
		probeCalls.Add(1)
		return acp.ErrIsolationUnavailable
	})

	replayed := workDecode[domain.EpicResearchAttempt](t, f.call(f.owner, http.MethodPost, researchPath, key, map[string]any{"expected_version": 0}, 200))
	if replayed != enqueued || probeCalls.Load() != 0 {
		t.Fatalf("replay mutated receipt or called probe: got=%+v want=%+v probeCalls=%d", replayed, enqueued, probeCalls.Load())
	}
	// Same key with mismatched version conflicts before probe; unauthorized agent gets 401 before receipt lookup.
	f.call(f.owner, http.MethodPost, researchPath, key, map[string]any{"expected_version": 1}, 409)
	req := workDecode[domain.Request](t, f.call(f.owner, http.MethodPost, "/acp/v1/requests", uuid.NewV4().String(), map[string]any{"project_id": project, "goal": "agent auth test"}, 200))
	_, grant := claimRunningAPIGrant(t, &f, project, req.ID, domain.Coordinator, "auth")
	f.call(grant, http.MethodPost, researchPath, key, map[string]any{"expected_version": 0}, 401)
}

// TestEpicGoalResearchHTTPConcurrentClients verifies that two concurrent owners
// racing with different keys produce exactly one 200 attempt and one 409 conflict.
func TestEpicGoalResearchHTTPConcurrentClients(t *testing.T) {
	f := workAPI{t: t, path: privateDBPath(t), owner: app.RequestCredential{Token: uuid.NewV4().String()}}
	f.reopen()
	t.Cleanup(func() { _ = f.store.Close() })
	project, _, _ := gitEventProject(t, f.store)
	configureResearchAPIHandler(t, &f, project, true, func() error { return nil })

	goalsPath := "/acp/v1/projects/" + project + "/epic-goals"
	goal := workDecode[domain.EpicGoal](t, f.call(f.owner, http.MethodPost, goalsPath, uuid.NewV4().String(), map[string]string{"brief": "Concurrent HTTP race"}, 200))
	researchPath := goalsPath + "/" + goal.ID + "/research"

	var wg sync.WaitGroup
	var codes [2]int
	start := make(chan struct{})
	for i := range 2 {
		wg.Go(func() {
			<-start
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, researchPath, strings.NewReader(`{"expected_version":0}`))
			req.Host = "127.0.0.1:7331"
			req.Header.Set("Authorization", "Bearer "+f.owner.Token)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Idempotency-Key", uuid.NewV4().String())
			rec := httptest.NewRecorder()
			f.handler.ServeHTTP(rec, req)
			codes[i] = rec.Code
		})
	}
	close(start)
	wg.Wait()
	if (codes[0] != 200 || codes[1] != 409) && (codes[0] != 409 || codes[1] != 200) {
		t.Fatalf("expected one 200 and one 409 from concurrent research requests, got %v", codes)
	}
	// Stale expected_version also returns 409 after manual proposal advances version to 1.
	goal2 := workDecode[domain.EpicGoal](t, f.call(f.owner, http.MethodPost, goalsPath, uuid.NewV4().String(), map[string]string{"brief": "Stale version check"}, 200))
	if _, err := f.store.ReviseEpicGoalVersion(t.Context(), domain.RequestOwner, goal2.ID, uuid.NewV4().String(), store.ReviseEpicGoalVersionInput{
		ProjectID: project, ExpectedVersion: 0, Goal: "v1", Boundaries: []string{"local"},
		Criteria:      []domain.EpicGoalCriterion{{ID: "c1", Description: "d", Check: "ok", Required: true}},
		DeliveryScope: []domain.EpicGoalDeliveryItem{{Key: "i1", Title: "I1", CriteriaIDs: []string{"c1"}}},
	}); err != nil {
		t.Fatal(err)
	}
	f.call(f.owner, http.MethodPost, goalsPath+"/"+goal2.ID+"/research", uuid.NewV4().String(), map[string]any{"expected_version": 0}, 409)
}

type writeDeadlineRecorder struct {
	*httptest.ResponseRecorder
	deadline time.Time
}

func (r *writeDeadlineRecorder) SetWriteDeadline(d time.Time) error {
	r.deadline = d
	return nil
}

func configureResearchAPIHandlerWithCommand(t *testing.T, f *workAPI, projectID, commandPath string) {
	t.Helper()
	instance, err := f.store.RequestInstance(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	paths := local.Paths{DataDir: filepath.Dir(f.path)}
	cfg := acp.Config{
		Artelctl: "/usr/bin/true",
		Projects: map[string]acp.Project{
			projectID: {
				Research:    &acp.ResearchConfig{Mode: acp.ResearchLandlock},
				Coordinator: acp.Profile{Command: []string{commandPath}, Home: t.TempDir(), Model: "coord-model"},
				Developer:   acp.Profile{Command: []string{"/usr/bin/true"}, Home: t.TempDir(), Model: "dev-model"},
			},
		},
	}
	readiness := app.NewProjectReadiness(f.store, paths, instance, true, cfg)
	workspaces := app.NewRequestWorkspaces(f.store, paths.DataDir, app.WorkspaceForbiddenRoots(paths, instance, cfg)...)
	f.handler = protectWorkFixture(t, f.store, f.owner.Token, "127.0.0.1:7331", New(t.Context(), f.store,
		WithRequestWorkspaces(workspaces),
		WithProjectReadiness(readiness),
		WithResearchIsolationProbe(func() error { return nil }),
	))
}

// TestEpicGoalResearchHTTPDeadlineAndExecutableBoundary verifies that the
// research enqueue handler extends the HTTP write deadline past WorkspaceTimeout
// and rejects coordinator executables inside (or symlinked into) the repository
// at enqueue time without recording a queued attempt.
func TestEpicGoalResearchHTTPDeadlineAndExecutableBoundary(t *testing.T) {
	f := workAPI{t: t, path: privateDBPath(t), owner: app.RequestCredential{Token: uuid.NewV4().String()}}
	f.reopen()
	t.Cleanup(func() { _ = f.store.Close() })
	project, rootDir, _ := gitEventProject(t, f.store)
	goalsPath := "/acp/v1/projects/" + project + "/epic-goals"

	// 1. Valid command: enqueue extends response write deadline to WorkspaceTimeout + 5s.
	configureResearchAPIHandler(t, &f, project, true, func() error { return nil })
	goalOK := workDecode[domain.EpicGoal](t, f.call(f.owner, http.MethodPost, goalsPath, uuid.NewV4().String(), map[string]string{"brief": "Deadline check"}, 200))
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, goalsPath+"/"+goalOK.ID+"/research", strings.NewReader(`{"expected_version":0}`))
	req.Host = "127.0.0.1:7331"
	req.Header.Set("Authorization", "Bearer "+f.owner.Token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", uuid.NewV4().String())
	before := time.Now()
	rec := &writeDeadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
	f.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 enqueue, got %d: %s", rec.Code, rec.Body.String())
	}
	if rec.deadline.Before(before.Add(app.WorkspaceTimeout)) {
		t.Fatalf("expected write deadline >= %v (WorkspaceTimeout+5s), got %v", before.Add(app.WorkspaceTimeout), rec.deadline)
	}

	// 2. Coordinator executable inside the repository or symlinked into it is rejected 409 before enqueueing.
	inRepoBin := filepath.Join(rootDir, "in-repo-coord.sh")
	// #nosec G306 -- Executable test fixture inside temporary test repository.
	if err := os.WriteFile(inRepoBin, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	symlinkBin := filepath.Join(t.TempDir(), "coord-link.sh")
	if err := os.Symlink(inRepoBin, symlinkBin); err != nil {
		t.Fatal(err)
	}
	goalBad := workDecode[domain.EpicGoal](t, f.call(f.owner, http.MethodPost, goalsPath, uuid.NewV4().String(), map[string]string{"brief": "Boundary check"}, 200))
	for _, cmdPath := range []string{inRepoBin, symlinkBin} {
		configureResearchAPIHandlerWithCommand(t, &f, project, cmdPath)
		raw := f.call(f.owner, http.MethodPost, goalsPath+"/"+goalBad.ID+"/research", uuid.NewV4().String(), map[string]any{"expected_version": 0}, 409)
		if strings.Contains(string(raw), rootDir) || strings.Contains(string(raw), cmdPath) {
			t.Fatalf("enqueue boundary error leaked path: %s", raw)
		}
		view := workDecode[domain.EpicGoalView](t, f.call(f.owner, http.MethodGet, goalsPath+"/"+goalBad.ID, "", nil, 200))
		if view.Research != nil {
			t.Fatalf("unsafe coordinator command %q must not enqueue an attempt: %+v", cmdPath, view.Research)
		}
	}
}

func TestEpicGoalResearchExactReplaySurvivesBrokenDependency(t *testing.T) {
	f := workAPI{t: t, path: privateDBPath(t), owner: app.RequestCredential{Token: uuid.NewV4().String()}}
	f.reopen()
	t.Cleanup(func() { _ = f.store.Close() })
	project, rootDir, head := gitEventProject(t, f.store)

	home := filepath.Join(t.TempDir(), "research-home")
	if err := local.EnsurePrivateDir(home); err != nil {
		t.Fatal(err)
	}
	policy := filepath.Join(home, "policy.toml")
	if err := local.WritePrivateFile(policy, []byte("synthetic policy"), false); err != nil {
		t.Fatal(err)
	}
	binDir := t.TempDir()
	fakeNode := filepath.Join(binDir, "node")
	// #nosec G306 -- Synthetic executable fixture in temp directory.
	if err := os.WriteFile(fakeNode, []byte("synthetic-node"), 0o700); err != nil {
		t.Fatal(err)
	}
	adapterScript := filepath.Join(binDir, "adapter.mjs")
	if err := os.WriteFile(adapterScript, []byte("console.log('ok')\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	nativeCfg := &acp.ResearchConfig{
		TrustedAdapter: true,
		Profile:        &acp.Profile{Command: []string{fakeNode, adapterScript}, Home: home, Model: "fake-model"},
		SandboxOption:  &acp.Option{ID: "mode", Value: "native-safe"},
		PolicyFile:     policy,
	}
	paths := local.Paths{DataDir: filepath.Dir(f.path)}
	configureResearchAPIHandlerWithProbes(t, &f, project, true, nativeCfg, func() error { return nil }, func() error { return acp.ErrIsolationUnavailable }, paths, "/usr/bin/true")

	goalsPath := "/acp/v1/projects/" + project + "/epic-goals"
	goal := workDecode[domain.EpicGoal](t, f.call(f.owner, http.MethodPost, goalsPath, uuid.NewV4().String(), map[string]string{"brief": "Replay after broken dependency"}, 200))
	key := uuid.NewV4().String()
	enqueued := workDecode[domain.EpicResearchAttempt](t, f.call(f.owner, http.MethodPost, goalsPath+"/"+goal.ID+"/research", key, map[string]any{"expected_version": 0}, 200))
	if enqueued.State != domain.EpicResearchQueued || enqueued.BaseSHA != head {
		t.Fatalf("unexpected enqueued attempt: %+v", enqueued)
	}

	// Break the Node script dependency after enqueueing.
	if err := os.Remove(adapterScript); err != nil {
		t.Fatal(err)
	}

	// Exact replay with original Idempotency-Key still returns the saved receipt before launch checks.
	replayed := workDecode[domain.EpicResearchAttempt](t, f.call(f.owner, http.MethodPost, goalsPath+"/"+goal.ID+"/research", key, map[string]any{"expected_version": 0}, 200))
	if replayed != enqueued {
		t.Fatalf("exact replay changed receipt after broken dependency: got=%+v want=%+v", replayed, enqueued)
	}

	// New enqueue on a fresh goal rejects with 409 without leaking paths; manual propose remains available.
	assertManualProposeWorksWhenResearchUnavailable(t, &f, project, rootDir)
}
