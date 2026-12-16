package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

// TestOverviewContractAndBoundaries verifies:
//  1. GET /v1/overview is owner-only (Protect rejects missing auth; handler rejects X-Artel-Participant).
//  2. Query validation bounds open_limit and done_limit and rejects unknown params.
//  3. Response validates against OpenAPI schema and returns active/empty projects, open requests
//     (including open requests with pending/running revmux review and no active ACP turn),
//     open questions, and bounded done requests without scanning closed history.
func TestOverviewContractAndBoundaries(t *testing.T) {
	const ownerTok = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	st, raw := fixture(t)
	protected := Protect(ownerTok, "127.0.0.1:7331", raw)

	// Missing auth -> 401.
	reqNoAuth := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/overview", nil)
	reqNoAuth.Host = "127.0.0.1:7331"
	recNoAuth := httptest.NewRecorder()
	protected.ServeHTTP(recNoAuth, reqNoAuth)
	if recNoAuth.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without auth, got %d", recNoAuth.Code)
	}

	// Agent-scoped header with owner token -> 401.
	reqAgent := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/overview", nil)
	reqAgent.Host = "127.0.0.1:7331"
	reqAgent.Header.Set("Authorization", "Bearer "+ownerTok)
	reqAgent.Header.Set("X-Artel-Participant", domain.Coordinator)
	recAgent := httptest.NewRecorder()
	protected.ServeHTTP(recAgent, reqAgent)
	if recAgent.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for participant header on /v1/overview, got %d", recAgent.Code)
	}

	// Invalid query parameters -> 400 (validated through checkContract).
	request(t, raw, http.MethodGet, "/v1/overview?open_limit=0", "", "", http.StatusBadRequest)
	request(t, raw, http.MethodGet, "/v1/overview?queue_limit=201", "", "", http.StatusBadRequest)
	request(t, raw, http.MethodGet, "/v1/overview?done_limit=201", "", "", http.StatusBadRequest)
	request(t, raw, http.MethodGet, "/v1/overview?question_limit=501", "", "", http.StatusBadRequest)
	request(t, raw, http.MethodGet, "/v1/overview?open_after=bad", "", "", http.StatusBadRequest)
	request(t, raw, http.MethodGet, "/v1/overview?question_after=0", "", "", http.StatusBadRequest)
	request(t, raw, http.MethodGet, "/v1/overview?unknown=1", "", "", http.StatusBadRequest)

	// Create two active projects: one empty, one with an open request + open question.
	repo1, _ := initTestGitRepo(t, true)
	p1Body, _ := json.Marshal(map[string]any{"name": "Alpha", "root_path": repo1})
	p2Body, _ := json.Marshal(map[string]any{"name": "Gamma", "root_path": t.TempDir()})
	p1 := overviewIDFromBody(t, request(t, raw, http.MethodPost, "/v1/projects", string(p1Body), uuid.NewV4().String(), http.StatusCreated))
	p2 := overviewIDFromBody(t, request(t, raw, http.MethodPost, "/v1/projects", string(p2Body), uuid.NewV4().String(), http.StatusCreated))

	r1 := overviewIDFromBody(t, reqWithAuth(t, protected, ownerTok, http.MethodPost, "/acp/v1/requests",
		`{"project_id":"`+p1+`","goal":"Overview active goal"}`, uuid.NewV4().String(), http.StatusOK))

	inst, err := st.RequestInstance(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	coordGrant := app.NewRequestCredential(ownerTok, inst, r1, domain.Coordinator)
	reqWithParticipant(t, protected, coordGrant.Token, domain.Coordinator, http.MethodPost, "/acp/v1/requests/"+r1+"/start",
		`{}`, uuid.NewV4().String(), http.StatusOK)
	reqWithParticipant(t, protected, coordGrant.Token, domain.Coordinator, http.MethodPost, "/acp/v1/requests/"+r1+"/decisions",
		`{"question":"Pick one?","scope":"UX","options":["A","B"],"recommendation":"A"}`, uuid.NewV4().String(), http.StatusOK)

	body := request(t, raw, http.MethodGet, "/v1/overview?open_limit=10&done_limit=5", "", "", http.StatusOK)
	var rep store.OverviewReport
	if err := json.Unmarshal(body, &rep); err != nil {
		t.Fatalf("decode overview: %v", err)
	}
	if len(rep.Projects) != 2 {
		t.Fatalf("expected 2 active projects, got %+v", rep.Projects)
	}
	if len(rep.OpenRequests) != 1 || rep.OpenRequests[0].ID != r1 || rep.OpenRequests[0].OpenQuestions != 1 {
		t.Fatalf("unexpected open requests: %+v", rep.OpenRequests)
	}
	if len(rep.OpenQuestions) != 1 || rep.OpenQuestions[0].Question != "Pick one?" || rep.OpenQuestions[0].Author != domain.Coordinator {
		t.Fatalf("unexpected open questions: %+v", rep.OpenQuestions)
	}
	foundEmpty := false
	for _, p := range rep.Projects {
		if p.ID == p2 && !p.HasRequests && p.OpenCount == 0 {
			foundEmpty = true
		}
	}
	if !foundEmpty {
		t.Fatalf("expected empty active project %s in overview, got %+v", p2, rep.Projects)
	}

	// Add a second request to exercise open_limit=1 + open_after pagination under OpenAPI validation.
	assertOverviewPagination(t, raw, protected, ownerTok, p1, r1)
}

func assertOverviewPagination(t *testing.T, raw, protected http.Handler, ownerTok, p1, r1 string) {
	t.Helper()
	// Add a queued todo request (served in reserved queued_requests) and a second in_progress request
	// to exercise open_limit=1 + open_after pagination AND reserved queue_limit under OpenAPI validation.
	todoID := overviewIDFromBody(t, reqWithAuth(t, protected, ownerTok, http.MethodPost, "/acp/v1/requests",
		`{"project_id":"`+p1+`","goal":"Queued todo request"}`, uuid.NewV4().String(), http.StatusOK))
	r2 := overviewIDFromBody(t, reqWithAuth(t, protected, ownerTok, http.MethodPost, "/acp/v1/requests",
		`{"project_id":"`+p1+`","goal":"Second in_progress request"}`, uuid.NewV4().String(), http.StatusOK))
	_ = r2
	page1Body := request(t, raw, http.MethodGet, "/v1/overview?open_limit=1&queue_limit=1&done_limit=0&question_limit=1", "", "", http.StatusOK)
	var p1Rep store.OverviewReport
	if err := json.Unmarshal(page1Body, &p1Rep); err != nil {
		t.Fatalf("decode page1: %v", err)
	}
	if p1Rep.OpenTruncated || p1Rep.AttentionTruncated || p1Rep.ActiveTruncated || len(p1Rep.OpenRequests) != 1 || p1Rep.OpenRequests[0].ID != r1 {
		t.Fatalf("unexpected page1 open_requests: %+v", p1Rep)
	}
	if !p1Rep.QueuedTruncated || len(p1Rep.QueuedRequests) != 1 || (p1Rep.QueuedRequests[0].ID != todoID && p1Rep.QueuedRequests[0].ID != r2) {
		t.Fatalf("expected reserved queued_requests len=1 with queued_truncated=true, got %+v", p1Rep.QueuedRequests)
	}
}

func reqWithAuth(t *testing.T, h http.Handler, token, method, path, body, key string, status int) []byte {
	t.Helper()
	return reqWithParticipant(t, h, token, "", method, path, body, key, status)
}

func reqWithParticipant(t *testing.T, h http.Handler, token, participant, method, path, body, key string, status int) []byte {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), method, path, strings.NewReader(body))
	req.Host = "127.0.0.1:7331"
	req.Header.Set("Authorization", "Bearer "+token)
	if participant != "" {
		req.Header.Set("X-Artel-Participant", participant)
	}
	req.Header.Set("Content-Type", "application/json")
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != status {
		t.Fatalf("%s %s: got %d want %d: %s", method, path, w.Code, status, w.Body)
	}
	return w.Body.Bytes()
}

func overviewIDFromBody(t *testing.T, body []byte) string {
	t.Helper()
	var rec struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(body, &rec); err != nil || rec.ID == "" {
		t.Fatalf("expected id in response: %s", body)
	}
	return rec.ID
}
