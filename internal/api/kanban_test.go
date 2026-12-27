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

	// Removed /v1/kanban/goals must stay 401 without valid owner auth and return 404 for authenticated owner.
	for _, goalPath := range []string{"/v1/kanban/goals", "/v1/kanban/goals?limit=1"} {
		rNoAuth := httptest.NewRequestWithContext(t.Context(), http.MethodGet, goalPath, nil)
		rNoAuth.Host = "127.0.0.1:7331"
		wNoAuth := httptest.NewRecorder()
		protected.ServeHTTP(wNoAuth, rNoAuth)
		if wNoAuth.Code != http.StatusUnauthorized {
			t.Fatalf("%s without auth: got %d want 401", goalPath, wNoAuth.Code)
		}

		rForeign := httptest.NewRequestWithContext(t.Context(), http.MethodGet, goalPath, nil)
		rForeign.Host = "127.0.0.1:7331"
		rForeign.Header.Set("Authorization", "Bearer "+coordGrant.Token)
		wForeign := httptest.NewRecorder()
		protected.ServeHTTP(wForeign, rForeign)
		if wForeign.Code != http.StatusUnauthorized {
			t.Fatalf("%s with foreign/participant token: got %d want 401", goalPath, wForeign.Code)
		}

		rOwner := httptest.NewRequestWithContext(t.Context(), http.MethodGet, goalPath, nil)
		rOwner.Host = "127.0.0.1:7331"
		rOwner.Header.Set("Authorization", "Bearer "+ownerTok)
		wOwner := httptest.NewRecorder()
		protected.ServeHTTP(wOwner, rOwner)
		if wOwner.Code != http.StatusNotFound {
			t.Fatalf("%s with owner auth: got %d want 404 body=%s", goalPath, wOwner.Code, wOwner.Body.String())
		}
	}

	// /v1/kanban/tasks auth rejections: missing auth, participant token, and owner token with agent headers -> 401.
	const tasksPath = "/v1/kanban/tasks"
	rNoAuth := httptest.NewRequestWithContext(t.Context(), http.MethodGet, tasksPath, nil)
	rNoAuth.Host = "127.0.0.1:7331"
	wNoAuth := httptest.NewRecorder()
	protected.ServeHTTP(wNoAuth, rNoAuth)
	if wNoAuth.Code != http.StatusUnauthorized {
		t.Fatalf("%s without auth: got %d want 401", tasksPath, wNoAuth.Code)
	}

	rForeign := httptest.NewRequestWithContext(t.Context(), http.MethodGet, tasksPath, nil)
	rForeign.Host = "127.0.0.1:7331"
	rForeign.Header.Set("Authorization", "Bearer "+coordGrant.Token)
	wForeign := httptest.NewRecorder()
	protected.ServeHTTP(wForeign, rForeign)
	if wForeign.Code != http.StatusUnauthorized {
		t.Fatalf("%s with foreign/participant token: got %d want 401", tasksPath, wForeign.Code)
	}

	for _, hdr := range []string{"X-Artel-Participant", "X-Artel-Claim"} {
		rHdr := httptest.NewRequestWithContext(t.Context(), http.MethodGet, tasksPath, nil)
		rHdr.Host = "127.0.0.1:7331"
		rHdr.Header.Set("Authorization", "Bearer "+ownerTok)
		rHdr.Header.Set(hdr, domain.Coordinator)
		wHdr := httptest.NewRecorder()
		protected.ServeHTTP(wHdr, rHdr)
		if wHdr.Code != http.StatusUnauthorized {
			t.Fatalf("%s with %s: got %d want 401", tasksPath, hdr, wHdr.Code)
		}
	}

	// Bad query parameters (including removed legacy goal_id) -> 400 invalid (validated against OpenAPI error contract).
	badPaths := []string{
		"/v1/kanban/tasks?limit=0",
		"/v1/kanban/tasks?limit=201",
		"/v1/kanban/tasks?project_id=not-a-uuid",
		"/v1/kanban/tasks?goal_id=" + uuid.NewV4().String(),
		"/v1/kanban/tasks?goal_id=not-a-uuid",
		"/v1/kanban/tasks?goal_id=",
		"/v1/kanban/tasks?after=3:1:0",
		"/v1/kanban/tasks?after=1:0:0",
		"/v1/kanban/tasks?unknown=1",
		"/v1/kanban/tasks?limit=1;after=1:1:0",
	}
	for _, p := range badPaths {
		body := request(t, raw, http.MethodGet, p, "", "", http.StatusBadRequest)
		if errMap := decodeRawErrorMap(t, body); errMap["code"] != "invalid_request" {
			t.Fatalf("%s: expected code=invalid_request, got %s", p, body)
		}
	}

	// Closed store -> 500 without leaking sqlite internals.
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	body := request(t, raw, http.MethodGet, tasksPath, "", "", http.StatusInternalServerError)
	if strings.Contains(strings.ToLower(string(body)), "sqlite") || strings.Contains(strings.ToLower(string(body)), "sql") {
		t.Fatalf("%s leaked internal error: %s", tasksPath, body)
	}
}

func seedKanbanAPIFixture(t *testing.T, st *store.Store, raw, protected http.Handler, ownerTok string) (p1, secretRoot string) {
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

	// Two additional cardless requests in p1 and one in p2 to verify project filtering and pagination.
	reqWithAuth(t, protected, ownerTok, http.MethodPost, "/acp/v1/requests",
		`{"project_id":"`+p1+`","goal":"Cardless task A"}`, uuid.NewV4().String(), http.StatusOK)
	reqWithAuth(t, protected, ownerTok, http.MethodPost, "/acp/v1/requests",
		`{"project_id":"`+p1+`","goal":"Cardless task B"}`, uuid.NewV4().String(), http.StatusOK)
	reqWithAuth(t, protected, ownerTok, http.MethodPost, "/acp/v1/requests",
		`{"project_id":"`+p2+`","goal":"Project 2 task"}`, uuid.NewV4().String(), http.StatusOK)
	return p1, secretRoot
}

func TestKanbanAPISuccessFiltersPaginationAndNoSecrets(t *testing.T) {
	const ownerTok = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	st, raw := fixture(t)
	protected := Protect(ownerTok, "127.0.0.1:7331", raw)
	p1, secretRoot := seedKanbanAPIFixture(t, st, raw, protected, ownerTok)

	// GET /v1/kanban/tasks across project 1 with limit=2 walks all 4 items (2 standalone cards + 2 cardless requests).
	seen := collectAPITasksPages(t, raw, p1, ownerTok, secretRoot)
	if len(seen) != 4 {
		t.Fatalf("expected 4 project 1 tasks (2 standalone cards + 2 cardless requests), got %d", len(seen))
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
	assertKanbanSharedFilesAndReceipt(t, raw, protected, st, ownerTok, inst, projID, repoRoot, filesPath, coordGrant.Token, ws, dirtySnap, secretContent)
}

func assertKanbanSharedFilesAndReceipt(
	t *testing.T,
	raw, protected http.Handler,
	st *store.Store,
	ownerTok, inst, projID, repoRoot, filesPath, coordTok string,
	ws store.RequestWorkspace,
	dirtySnap app.RequestWorkspaceFilesSnapshot,
	secretContent string,
) {
	t.Helper()
	if len(dirtySnap.SharedFiles) != 0 || dirtySnap.SharedFilesIncomplete {
		t.Fatalf("single active request must not report shared_files, got %+v", dirtySnap)
	}
	// Second active request in the same repository edits roles.go + .env.local + own.go ->
	// shared_files lists only safe overlapping path "roles.go" (never .env.local or secrets),
	// and disappears once the sibling reverts roles.go.
	req2ID := overviewIDFromBody(t, reqWithAuth(t, protected, ownerTok, http.MethodPost, "/acp/v1/requests",
		`{"project_id":"`+projID+`","goal":"Sibling editing shared file"}`, uuid.NewV4().String(), http.StatusOK))
	coord2Grant := app.NewRequestCredential(ownerTok, inst, req2ID, domain.Coordinator)
	reqWithParticipant(t, protected, coord2Grant.Token, domain.Coordinator, http.MethodPost, "/acp/v1/requests/"+req2ID+"/start",
		`{}`, uuid.NewV4().String(), http.StatusOK)
	ws2, found2, err := st.RequestWorkspace(t.Context(), req2ID)
	if err != nil || !found2 {
		t.Fatalf("expected sibling ready workspace, found=%v err=%v", found2, err)
	}
	writeKanbanTestFile(t, ws2.WorktreePath, "roles.go", "package auth\n// sibling edit\n")
	writeKanbanTestFile(t, ws2.WorktreePath, "own.go", "package auth\n")
	writeKanbanTestFile(t, ws2.WorktreePath, ".env.local", "OTHER_SECRET=123\n")

	sharedBody := request(t, raw, http.MethodGet, filesPath, "", "", http.StatusOK)
	assertNoKanbanSecrets(t, sharedBody, ownerTok, repoRoot, ws.WorktreePath, ws.RepoCommonDir, ws2.WorktreePath, ".env.local", secretContent, "OTHER_SECRET")
	var sharedSnap app.RequestWorkspaceFilesSnapshot
	if err := json.Unmarshal(sharedBody, &sharedSnap); err != nil {
		t.Fatal(err)
	}
	if len(sharedSnap.SharedFiles) != 1 || sharedSnap.SharedFiles[0].RequestID != req2ID ||
		sharedSnap.SharedFiles[0].ProjectName != "FilesProj" ||
		len(sharedSnap.SharedFiles[0].Files) != 1 || sharedSnap.SharedFiles[0].Files[0] != "roles.go" ||
		!sharedSnap.SharedFiles[0].Incomplete {
		t.Fatalf("unexpected shared_files snapshot: %+v", sharedSnap)
	}

	if err := os.Remove(filepath.Join(ws2.WorktreePath, "roles.go")); err != nil {
		t.Fatal(err)
	}
	revertedBody := request(t, raw, http.MethodGet, filesPath, "", "", http.StatusOK)
	var revertedSnap app.RequestWorkspaceFilesSnapshot
	if err := json.Unmarshal(revertedBody, &revertedSnap); err != nil {
		t.Fatal(err)
	}
	if len(revertedSnap.SharedFiles) != 0 {
		t.Fatalf("expected shared_files to disappear after sibling revert, got %+v", revertedSnap.SharedFiles)
	}

	assertMutationReceiptEndpoint(t, protected, ownerTok, coordTok, projID)
}

func assertMutationReceiptEndpoint(t *testing.T, protected http.Handler, ownerTok, coordTok, projID string) {
	t.Helper()
	receiptKey := uuid.NewV4().String()
	assertKanbanFilesUnauthorized(t, protected, "/acp/v1/receipts/"+receiptKey, ownerTok, coordTok)
	reqWithAuth(t, protected, ownerTok, http.MethodGet, "/acp/v1/receipts/not-a-uuid", "", "", http.StatusBadRequest)
	missBody := reqWithAuth(t, protected, ownerTok, http.MethodGet, "/acp/v1/receipts/"+receiptKey, "", "", http.StatusOK)
	var miss store.MutationReceiptStatus
	if err := json.Unmarshal(missBody, &miss); err != nil || miss.Found || miss.Key != receiptKey {
		t.Fatalf("expected missing receipt, got %+v err=%v", miss, err)
	}
	reqWithAuth(t, protected, ownerTok, http.MethodPost, "/acp/v1/requests",
		`{"project_id":"`+projID+`","goal":"Receipt check request"}`, receiptKey, http.StatusOK)
	hitBody := reqWithAuth(t, protected, ownerTok, http.MethodGet, "/acp/v1/receipts/"+receiptKey, "", "", http.StatusOK)
	var hit store.MutationReceiptStatus
	if err := json.Unmarshal(hitBody, &hit); err != nil || !hit.Found || hit.Method != "ACP" || hit.Path != "create" || hit.Status != http.StatusOK {
		t.Fatalf("expected committed receipt, got %+v err=%v", hit, err)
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
