package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

func TestKanbanAPIAuthAndValidationRejections(t *testing.T) {
	const ownerTok = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	st, raw := fixture(t)
	protected := Protect(ownerTok, "127.0.0.1:7331", raw)

	// Create a project and request so we can mint a real participant credential and prove it is rejected.
	pBody, _ := json.Marshal(map[string]any{"name": "AuthProj", "root_path": t.TempDir()})
	projID := overviewIDFromBody(t, request(t, raw, http.MethodPost, "/v1/projects", string(pBody), uuid.NewV4().String(), http.StatusCreated))
	reqID := overviewIDFromBody(t, reqWithAuth(t, protected, ownerTok, http.MethodPost, "/acp/v1/requests",
		`{"project_id":"`+projID+`","goal":"Auth check"}`, uuid.NewV4().String(), http.StatusOK))
	inst, err := st.RequestInstance(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	coordGrant := app.NewRequestCredential(ownerTok, inst, reqID, domain.Coordinator)

	for _, path := range []string{"/v1/kanban/goals", "/v1/kanban/tasks"} {
		// Missing auth -> 401.
		rNoAuth := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil)
		rNoAuth.Host = "127.0.0.1:7331"
		wNoAuth := httptest.NewRecorder()
		protected.ServeHTTP(wNoAuth, rNoAuth)
		if wNoAuth.Code != http.StatusUnauthorized {
			t.Fatalf("%s without auth: got %d want 401", path, wNoAuth.Code)
		}

		// Foreign / participant token -> 401.
		rForeign := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil)
		rForeign.Host = "127.0.0.1:7331"
		rForeign.Header.Set("Authorization", "Bearer "+coordGrant.Token)
		wForeign := httptest.NewRecorder()
		protected.ServeHTTP(wForeign, rForeign)
		if wForeign.Code != http.StatusUnauthorized {
			t.Fatalf("%s with foreign/participant token: got %d want 401", path, wForeign.Code)
		}

		// Owner token with agent header -> 401.
		for _, hdr := range []string{"X-Artel-Participant", "X-Artel-Claim"} {
			rHdr := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil)
			rHdr.Host = "127.0.0.1:7331"
			rHdr.Header.Set("Authorization", "Bearer "+ownerTok)
			rHdr.Header.Set(hdr, domain.Coordinator)
			wHdr := httptest.NewRecorder()
			protected.ServeHTTP(wHdr, rHdr)
			if wHdr.Code != http.StatusUnauthorized {
				t.Fatalf("%s with %s: got %d want 401", path, hdr, wHdr.Code)
			}
		}
	}

	// Bad query parameters -> 400 (all validated against OpenAPI error contract).
	badPaths := []string{
		"/v1/kanban/goals?limit=0",
		"/v1/kanban/goals?limit=201",
		"/v1/kanban/goals?project_id=not-a-uuid",
		"/v1/kanban/goals?after=0",
		"/v1/kanban/goals?after=bad",
		"/v1/kanban/goals?goal_id=" + uuid.NewV4().String(),
		"/v1/kanban/goals?limit=1;after=1",
		"/v1/kanban/goals?limit=1&limit=2",
		"/v1/kanban/tasks?limit=0",
		"/v1/kanban/tasks?limit=201",
		"/v1/kanban/tasks?project_id=not-a-uuid",
		"/v1/kanban/tasks?goal_id=not-a-uuid",
		"/v1/kanban/tasks?after=3:1:0",
		"/v1/kanban/tasks?after=1:0:0",
		"/v1/kanban/tasks?unknown=1",
		"/v1/kanban/tasks?limit=1;after=1:1:0",
	}
	for _, p := range badPaths {
		request(t, raw, http.MethodGet, p, "", "", http.StatusBadRequest)
	}

	// Closed store -> 500 without leaking sqlite internals.
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/v1/kanban/goals", "/v1/kanban/tasks"} {
		body := request(t, raw, http.MethodGet, path, "", "", http.StatusInternalServerError)
		if strings.Contains(strings.ToLower(string(body)), "sqlite") || strings.Contains(strings.ToLower(string(body)), "sql") {
			t.Fatalf("%s leaked internal error: %s", path, body)
		}
	}
}

func seedKanbanAPIFixture(t *testing.T, st *store.Store, raw, protected http.Handler, ownerTok string) (p1, g1ID, secretRoot string) {
	t.Helper()
	secretRoot, _ = initTestGitRepo(t, true)
	p1Body, _ := json.Marshal(map[string]any{"name": "Alpha", "root_path": secretRoot})
	p2Body, _ := json.Marshal(map[string]any{"name": "Beta", "root_path": t.TempDir()})
	p1 = overviewIDFromBody(t, request(t, raw, http.MethodPost, "/v1/projects", string(p1Body), uuid.NewV4().String(), http.StatusCreated))
	p2 := overviewIDFromBody(t, request(t, raw, http.MethodPost, "/v1/projects", string(p2Body), uuid.NewV4().String(), http.StatusCreated))

	standaloneID := overviewIDFromBody(t, reqWithAuth(t, protected, ownerTok, http.MethodPost, "/acp/v1/requests",
		`{"project_id":"`+p1+`","goal":"Standalone API task"}`, uuid.NewV4().String(), http.StatusOK))
	inst, err := st.RequestInstance(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	coordGrant := app.NewRequestCredential(ownerTok, inst, standaloneID, domain.Coordinator)
	reqWithParticipant(t, protected, coordGrant.Token, domain.Coordinator, http.MethodPost, "/acp/v1/requests/"+standaloneID+"/start",
		`{}`, uuid.NewV4().String(), http.StatusOK)
	reqWithParticipant(t, protected, coordGrant.Token, domain.Coordinator, http.MethodPost, "/acp/v1/requests/"+standaloneID+"/cards",
		`{"title":"Card One"}`, uuid.NewV4().String(), http.StatusOK)
	reqWithParticipant(t, protected, coordGrant.Token, domain.Coordinator, http.MethodPost, "/acp/v1/requests/"+standaloneID+"/cards",
		`{"title":"Card Two"}`, uuid.NewV4().String(), http.StatusOK)

	goalRes, err := st.RequestEpicGoal(t.Context(), domain.RequestOwner, uuid.NewV4().String(), store.RequestEpicGoalInput{
		ProjectID: p1, Brief: "API epic brief",
	})
	if err != nil {
		t.Fatal(err)
	}
	var g1 domain.EpicGoal
	_ = json.Unmarshal(goalRes.Body, &g1)
	if _, err := st.ReviseEpicGoalVersion(t.Context(), domain.RequestOwner, g1.ID, uuid.NewV4().String(), store.ReviseEpicGoalVersionInput{
		ProjectID: p1, ExpectedVersion: 0, Goal: "Deliver API epic",
		Boundaries: []string{"No host leaks"},
		Criteria:   []domain.EpicGoalCriterion{{ID: "c1", Description: "API green", Check: "go test ./internal/api", Required: true}},
		DeliveryScope: []domain.EpicGoalDeliveryItem{
			{Key: "part-a", Title: "Part A", CriteriaIDs: []string{"c1"}},
			{Key: "part-b", Title: "Part B", CriteriaIDs: []string{"c1"}, DependsOn: []string{"part-a"}},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DecideEpicGoal(t.Context(), domain.RequestOwner, g1.ID, uuid.NewV4().String(), store.DecideEpicGoalInput{
		ProjectID: p1, ExpectedVersion: 1, Decision: domain.EpicGoalDecisionApproved,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.RequestEpicGoal(t.Context(), domain.RequestOwner, uuid.NewV4().String(), store.RequestEpicGoalInput{
		ProjectID: p2, Brief: "Project 2 idea",
	}); err != nil {
		t.Fatal(err)
	}
	return p1, g1.ID, secretRoot
}

func TestKanbanAPISuccessFiltersPaginationAndNoSecrets(t *testing.T) {
	const ownerTok = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	st, raw := fixture(t)
	protected := Protect(ownerTok, "127.0.0.1:7331", raw)
	p1, g1ID, secretRoot := seedKanbanAPIFixture(t, st, raw, protected, ownerTok)

	// GET /v1/kanban/goals with limit=1 paginates cleanly and validates against OpenAPI.
	gPage1Bytes := request(t, raw, http.MethodGet, "/v1/kanban/goals?limit=1", "", "", http.StatusOK)
	assertNoKanbanSecrets(t, gPage1Bytes, ownerTok, secretRoot)
	var gPage1 store.KanbanGoalsReport
	if err := json.Unmarshal(gPage1Bytes, &gPage1); err != nil {
		t.Fatal(err)
	}
	if len(gPage1.Goals) != 1 || !gPage1.Truncated || gPage1.NextAfter == "" {
		t.Fatalf("unexpected goals page 1: %+v", gPage1)
	}
	gPage2Bytes := request(t, raw, http.MethodGet, "/v1/kanban/goals?limit=1&after="+gPage1.NextAfter, "", "", http.StatusOK)
	var gPage2 store.KanbanGoalsReport
	if err := json.Unmarshal(gPage2Bytes, &gPage2); err != nil {
		t.Fatal(err)
	}
	if len(gPage2.Goals) != 1 || gPage2.Truncated || gPage2.Goals[0].ID != g1ID || gPage2.Goals[0].Stage != "in_progress" {
		t.Fatalf("unexpected goals page 2: %+v", gPage2)
	}

	// GET /v1/kanban/tasks filtered by goal_id returns only the 2 linked works (cardless).
	goalTasksBytes := request(t, raw, http.MethodGet, "/v1/kanban/tasks?goal_id="+g1ID, "", "", http.StatusOK)
	assertNoKanbanSecrets(t, goalTasksBytes, ownerTok, secretRoot)
	var goalTasks store.KanbanTasksReport
	if err := json.Unmarshal(goalTasksBytes, &goalTasks); err != nil {
		t.Fatal(err)
	}
	if len(goalTasks.Tasks) != 2 || goalTasks.Truncated {
		t.Fatalf("expected 2 linked goal tasks, got %+v", goalTasks)
	}

	// GET /v1/kanban/tasks across project 1 with limit=2 walks all 4 items (2 linked cardless + 2 standalone cards).
	seen := collectAPITasksPages(t, raw, p1, ownerTok, secretRoot)
	if len(seen) != 4 {
		t.Fatalf("expected 4 project 1 tasks (2 standalone cards + 2 linked cardless), got %d", len(seen))
	}
}

func collectAPITasksPages(t *testing.T, raw http.Handler, projectID, ownerTok, secretRoot string) map[string]bool {
	t.Helper()
	seen := map[string]bool{}
	after := ""
	for {
		path := "/v1/kanban/tasks?project_id=" + projectID + "&limit=2"
		if after != "" {
			path += "&after=" + after
		}
		b := request(t, raw, http.MethodGet, path, "", "", http.StatusOK)
		assertNoKanbanSecrets(t, b, ownerTok, secretRoot)
		var rep store.KanbanTasksReport
		if err := json.Unmarshal(b, &rep); err != nil {
			t.Fatal(err)
		}
		for _, item := range rep.Tasks {
			if seen[item.ID] {
				t.Fatalf("duplicate task across HTTP pages: %s", item.ID)
			}
			seen[item.ID] = true
		}
		if !rep.Truncated {
			return seen
		}
		after = rep.NextAfter
	}
}

func assertNoKanbanSecrets(t *testing.T, body []byte, forbidden ...string) {
	t.Helper()
	s := string(body)
	for _, needle := range forbidden {
		if strings.Contains(s, needle) {
			t.Fatalf("kanban response leaked forbidden string %q", needle)
		}
	}
}

func TestKanbanRequestFilesAPIAuthStatesAndNoSecrets(t *testing.T) {
	const ownerTok = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	st, raw := fixture(t)
	protected := Protect(ownerTok, "127.0.0.1:7331", raw)

	repoRoot, _ := initTestGitRepo(t, true)
	pBody, _ := json.Marshal(map[string]any{"name": "FilesProj", "root_path": repoRoot})
	projID := overviewIDFromBody(t, request(t, raw, http.MethodPost, "/v1/projects", string(pBody), uuid.NewV4().String(), http.StatusCreated))
	reqID := overviewIDFromBody(t, reqWithAuth(t, protected, ownerTok, http.MethodPost, "/acp/v1/requests",
		`{"project_id":"`+projID+`","goal":"Inspect files"}`, uuid.NewV4().String(), http.StatusOK))

	inst, err := st.RequestInstance(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	coordGrant := app.NewRequestCredential(ownerTok, inst, reqID, domain.Coordinator)

	// Auth rejections: missing token, assignment token, and agent headers -> 401.
	filesPath := "/v1/kanban/requests/" + reqID + "/files"
	assertKanbanFilesUnauthorized(t, protected, filesPath, ownerTok, coordGrant.Token)

	// Validation rejections: invalid UUID and client query args -> 400; missing request -> 404.
	request(t, raw, http.MethodGet, "/v1/kanban/requests/not-a-uuid/files", "", "", http.StatusBadRequest)
	request(t, raw, http.MethodGet, filesPath+"?path=foo", "", "", http.StatusBadRequest)
	request(t, raw, http.MethodGet, "/v1/kanban/requests/"+uuid.NewV4().String()+"/files", "", "", http.StatusNotFound)

	// Todo request (not started yet) -> available=false (distinct from empty changes).
	todoBody := request(t, raw, http.MethodGet, filesPath, "", "", http.StatusOK)
	var todoSnap app.RequestWorkspaceFilesSnapshot
	if err := json.Unmarshal(todoBody, &todoSnap); err != nil {
		t.Fatal(err)
	}
	if todoSnap.Available || todoSnap.UnavailableReason != "request_not_active" || len(todoSnap.Files) != 0 {
		t.Fatalf("expected request_not_active for todo request, got %+v", todoSnap)
	}

	// Start request -> clean active worktree returns available=true, files=[] (no changes).
	reqWithParticipant(t, protected, coordGrant.Token, domain.Coordinator, http.MethodPost, "/acp/v1/requests/"+reqID+"/start",
		`{}`, uuid.NewV4().String(), http.StatusOK)
	ws, found, err := st.RequestWorkspace(t.Context(), reqID)
	if err != nil || !found {
		t.Fatalf("expected ready workspace, found=%v err=%v", found, err)
	}
	cleanBody := request(t, raw, http.MethodGet, filesPath, "", "", http.StatusOK)
	assertNoKanbanSecrets(t, cleanBody, ownerTok, repoRoot, ws.WorktreePath, ws.RepoCommonDir)
	var cleanSnap app.RequestWorkspaceFilesSnapshot
	if err := json.Unmarshal(cleanBody, &cleanSnap); err != nil {
		t.Fatal(err)
	}
	if !cleanSnap.Available || cleanSnap.Incomplete || len(cleanSnap.Files) != 0 || cleanSnap.BaseRevision == "" {
		t.Fatalf("expected clean available snapshot with empty files, got %+v", cleanSnap)
	}

	// Edit a safe file + add a hidden .env file -> returns only safe path, Incomplete=true, Hidden=true, no file content or host paths!
	const secretContent = "TOP_SECRET_VALUE_987654321"
	writeKanbanTestFile(t, ws.WorktreePath, "roles.go", "package auth\n// "+secretContent+"\n")
	writeKanbanTestFile(t, ws.WorktreePath, ".env.local", "TOKEN="+secretContent+"\n")
	dirtyBody := request(t, raw, http.MethodGet, filesPath, "", "", http.StatusOK)
	assertNoKanbanSecrets(t, dirtyBody, ownerTok, repoRoot, ws.WorktreePath, ws.RepoCommonDir, ".env.local", secretContent)
	var dirtySnap app.RequestWorkspaceFilesSnapshot
	if err := json.Unmarshal(dirtyBody, &dirtySnap); err != nil {
		t.Fatal(err)
	}
	if !dirtySnap.Available || !dirtySnap.Incomplete || !dirtySnap.Hidden || len(dirtySnap.Files) != 1 || dirtySnap.Files[0] != "roles.go" {
		t.Fatalf("unexpected dirty files snapshot: %+v", dirtySnap)
	}
}

func assertKanbanFilesUnauthorized(t *testing.T, protected http.Handler, path, ownerTok, foreignTok string) {
	t.Helper()
	rNoAuth := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil)
	rNoAuth.Host = "127.0.0.1:7331"
	wNoAuth := httptest.NewRecorder()
	protected.ServeHTTP(wNoAuth, rNoAuth)
	if wNoAuth.Code != http.StatusUnauthorized {
		t.Fatalf("%s without auth: got %d want 401", path, wNoAuth.Code)
	}
	rForeign := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil)
	rForeign.Host = "127.0.0.1:7331"
	rForeign.Header.Set("Authorization", "Bearer "+foreignTok)
	wForeign := httptest.NewRecorder()
	protected.ServeHTTP(wForeign, rForeign)
	if wForeign.Code != http.StatusUnauthorized {
		t.Fatalf("%s with assignment token: got %d want 401", path, wForeign.Code)
	}
	for _, hdr := range []string{"X-Artel-Participant", "X-Artel-Claim"} {
		rHdr := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil)
		rHdr.Host = "127.0.0.1:7331"
		rHdr.Header.Set("Authorization", "Bearer "+ownerTok)
		rHdr.Header.Set(hdr, domain.Coordinator)
		wHdr := httptest.NewRecorder()
		protected.ServeHTTP(wHdr, rHdr)
		if wHdr.Code != http.StatusUnauthorized {
			t.Fatalf("%s with %s: got %d want 401", path, hdr, wHdr.Code)
		}
	}
}

func writeKanbanTestFile(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}
