package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

func runAPIMTGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	// #nosec G204 -- Test helper invokes git with fixed arguments inside t.TempDir().
	cmd := exec.CommandContext(t.Context(), "git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Artel Test",
		"GIT_AUTHOR_EMAIL=artel@example.test",
		"GIT_COMMITTER_NAME=Artel Test",
		"GIT_COMMITTER_EMAIL=artel@example.test",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func setupAPIMergeTrainFixture(t *testing.T) (*store.Store, http.Handler, string, string) {
	t.Helper()
	tmp := t.TempDir()
	repo := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(repo, 0o700); err != nil {
		t.Fatal(err)
	}
	runAPIMTGit(t, repo, "init", "--initial-branch=main")
	if err := os.WriteFile(filepath.Join(repo, "f.txt"), []byte("v1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runAPIMTGit(t, repo, "add", "f.txt")
	runAPIMTGit(t, repo, "commit", "-m", "init")

	dataDir := filepath.Join(tmp, "data")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(t.Context(), filepath.Join(dataDir, "artel.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ws := app.NewRequestWorkspaces(st, dataDir)
	mt := app.NewMergeTrainService(st, ws)
	h := Protect("owner-secret", "127.0.0.1:7331", New(t.Context(), st, WithRequestWorkspaces(ws), WithMergeTrain(mt)))

	projRes := mtAPIReq(t, h, http.MethodPost, "/v1/projects", uuid.NewV4().String(), `{"name":"mt","root_path":`+mustJSON(repo)+`}`, http.StatusCreated)
	var proj domain.Project
	if err := json.Unmarshal(projRes.Body.Bytes(), &proj); err != nil {
		t.Fatal(err)
	}
	reqRes := mtAPIReq(t, h, http.MethodPost, "/acp/v1/requests", uuid.NewV4().String(), `{"project_id":`+mustJSON(proj.ID)+`,"goal":"task 1"}`, http.StatusOK)
	var req domain.Request
	if err := json.Unmarshal(reqRes.Body.Bytes(), &req); err != nil {
		t.Fatal(err)
	}
	return st, h, proj.ID, req.ID
}

func mtAPIReq(t *testing.T, h http.Handler, method, path, key, body string, wantCode int) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequestWithContext(t.Context(), method, path, strings.NewReader(body))
	r.Host = "127.0.0.1:7331"
	r.Header.Set("Authorization", "Bearer owner-secret")
	if body != "" {
		r.Header.Set("Content-Type", "application/json")
	}
	if key != "" {
		r.Header.Set("Idempotency-Key", key)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != wantCode {
		t.Fatalf("%s %s: status=%d want %d body=%s", method, path, w.Code, wantCode, w.Body.String())
	}
	rCheck := httptest.NewRequestWithContext(t.Context(), method, path, strings.NewReader(body))
	rCheck.Host = r.Host
	rCheck.Header = r.Header.Clone()
	checkContract(t, rCheck, w)
	return w
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func TestMergeTrainAPIContractOwnerOnlyAndNoHostPaths(t *testing.T) {
	// Observable failure: OpenAPI validation fails, agent grants can access merge
	// train endpoints, or host paths leak in JSON responses.
	_, h, projID, reqID := setupAPIMergeTrainFixture(t)

	enqKey := uuid.NewV4().String()
	enqBody := `{"request_id":` + mustJSON(reqID) + `,"target_branch":"main"}`
	w := mtAPIReq(t, h, http.MethodPost, "/acp/v1/projects/"+projID+"/merge-train/items", enqKey, enqBody, http.StatusCreated)
	if strings.Contains(w.Body.String(), "/tmp/") || strings.Contains(w.Body.String(), "source_project_root") {
		t.Fatalf("host path leaked in merge train response: %s", w.Body.String())
	}
	var det domain.MergeTrainItemDetail
	if err := json.Unmarshal(w.Body.Bytes(), &det); err != nil {
		t.Fatal(err)
	}
	// Idempotent replay with same key returns 201 and same item ID.
	wReplay := mtAPIReq(t, h, http.MethodPost, "/acp/v1/projects/"+projID+"/merge-train/items", enqKey, enqBody, http.StatusCreated)
	var detReplay domain.MergeTrainItemDetail
	if err := json.Unmarshal(wReplay.Body.Bytes(), &detReplay); err != nil || detReplay.Item.ID != det.Item.ID {
		t.Fatalf("replay mismatch: %+v vs %+v", detReplay.Item.ID, det.Item.ID)
	}

	// Read endpoints (project queue, global queue, item detail, kanban with merge_train summary).
	mtAPIReq(t, h, http.MethodGet, "/acp/v1/projects/"+projID+"/merge-train", "", "", http.StatusOK)
	mtAPIReq(t, h, http.MethodGet, "/v1/merge-train?project_id="+projID, "", "", http.StatusOK)
	mtAPIReq(t, h, http.MethodGet, "/acp/v1/merge-train/items/"+det.Item.ID, "", "", http.StatusOK)
	kw := mtAPIReq(t, h, http.MethodGet, "/v1/kanban/tasks?project_id="+projID, "", "", http.StatusOK)
	if !strings.Contains(kw.Body.String(), det.Item.ID) {
		t.Fatalf("expected kanban task to embed merge_train summary for %s, got %s", det.Item.ID, kw.Body.String())
	}

	// Agent participant/claim headers must be rejected with 401!
	agentReq := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/acp/v1/projects/"+projID+"/merge-train", nil)
	agentReq.Host = "127.0.0.1:7331"
	agentReq.Header.Set("Authorization", "Bearer owner-secret")
	agentReq.Header.Set("X-Artel-Participant", "coordinator")
	aw := httptest.NewRecorder()
	h.ServeHTTP(aw, agentReq)
	if aw.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for agent participant header, got %d %s", aw.Code, aw.Body.String())
	}

	// Reconcile fails closed with 409 in local-only mode (no external target).
	mtAPIReq(t, h, http.MethodPost, "/acp/v1/merge-train/items/"+det.Item.ID+"/reconcile", uuid.NewV4().String(), `{}`, http.StatusConflict)

	// Bump approval version & cancel item.
	wApp := mtAPIReq(t, h, http.MethodPost, "/acp/v1/merge-train/items/"+det.Item.ID+"/approval", uuid.NewV4().String(), `{"expected_version":1,"approval_version":2,"reason":"updated scope"}`, http.StatusOK)
	var detApp domain.MergeTrainItemDetail
	if err := json.Unmarshal(wApp.Body.Bytes(), &detApp); err != nil || detApp.Item.ApprovalVersion != 2 {
		t.Fatalf("expected approval_version=2, got %+v", detApp.Item)
	}
	wCancel := mtAPIReq(t, h, http.MethodPost, "/acp/v1/merge-train/items/"+det.Item.ID+"/cancel", uuid.NewV4().String(), `{"expected_version":2,"reason":"not needed"}`, http.StatusOK)
	var detCancel domain.MergeTrainItemDetail
	if err := json.Unmarshal(wCancel.Body.Bytes(), &detCancel); err != nil || detCancel.Item.State != domain.MergeTrainStateCancelled {
		t.Fatalf("expected cancelled state, got %+v", detCancel.Item)
	}

	// Explicit invalid enqueue fields must be rejected with 400 (preserving field presence).
	groupID := uuid.NewV4().String()
	for _, badBody := range []string{
		`{"request_id":"` + reqID + `","approval_version":0}`,
		`{"request_id":"` + reqID + `","approval_version":-1}`,
		`{"request_id":"` + reqID + `","approval_version":null}`,
		`{"request_id":"` + reqID + `","target_branch":""}`,
		`{"request_id":"` + reqID + `","target_branch":"   "}`,
		`{"delivery_group_id":"` + groupID + `","approval_version":0}`,
		`{"delivery_group_id":"` + groupID + `","target_branch":""}`,
		`{"delivery_group_id":"` + groupID + `","depends_on":[]}`,
	} {
		mtAPIReq(t, h, http.MethodPost, "/acp/v1/projects/"+projID+"/merge-train/items", uuid.NewV4().String(), badBody, http.StatusBadRequest)
	}
}
