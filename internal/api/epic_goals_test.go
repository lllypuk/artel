package api

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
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
	instance, err := f.store.RequestInstance(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	paths := local.Paths{DataDir: filepath.Dir(f.path)}
	var cfg acp.Config
	if acpLoaded {
		coordHome := t.TempDir()
		devHome := t.TempDir()
		cfg = acp.Config{
			Artelctl: "/usr/bin/true",
			Projects: map[string]acp.Project{
				projectID: {
					Coordinator: acp.Profile{Command: []string{"/usr/bin/true"}, Home: coordHome, Model: "coord-model"},
					Developer:   acp.Profile{Command: []string{"/usr/bin/true"}, Home: devHome, Model: "dev-model"},
				},
			},
		}
	}
	readiness := app.NewProjectReadiness(f.store, paths, instance, acpLoaded, cfg)
	workspaces := app.NewRequestWorkspaces(f.store, paths.DataDir, app.WorkspaceForbiddenRoots(paths, instance, cfg)...)
	f.handler = Protect(f.owner.Token, "127.0.0.1:7331", New(t.Context(), f.store,
		WithRequestWorkspaces(workspaces),
		WithProjectReadiness(readiness),
		WithResearchIsolationProbe(probe),
	))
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
