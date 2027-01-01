package api

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

// Observable failure: criteria-bearing create receipts, /checks endpoints, and
// acceptance_check work_blocked event pages must conform to api/openapi.yaml,
// and nested acceptance_checks specs must reject unknown keys, duplicate keys,
// and null values before pinning.
func TestAcceptanceChecksOpenAPIContractAndStrictSpecValidation(t *testing.T) {
	s, raw := fixture(t)
	protected := protectWorkFixture(t, s, "test-owner", "127.0.0.1:7331", raw)
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Host = "127.0.0.1:7331"
		r.Header.Set("Authorization", "Bearer test-owner")
		protected.ServeHTTP(w, r)
	})
	root := t.TempDir()

	// 1. Strict nested JSON validation on POST /v1/projects and POST /acp/v1/requests.
	for _, tc := range []struct {
		name string
		body string
	}{
		{"unknown_key", `{"name":"bad1","root_path":"` + root + `","acceptance_checks":[{"id":"c1","kind":"artifact","profile":"p1","extra":1}]}`},
		{"duplicate_key", `{"name":"bad2","root_path":"` + root + `","acceptance_checks":[{"id":"c1","kind":"artifact","profile":"p1","profile":"p2"}]}`},
		{"null_source", `{"name":"bad3","root_path":"` + root + `","acceptance_checks":[{"id":"c1","kind":"artifact","source":null,"profile":"p1"}]}`},
	} {
		t.Run("project_"+tc.name, func(t *testing.T) {
			request(t, h, http.MethodPost, "/v1/projects", tc.body, uuid.NewV4().String(), http.StatusBadRequest)
		})
	}

	projBody := request(t, h, http.MethodPost, "/v1/projects",
		`{"name":"accept-contract","root_path":"`+root+`","acceptance_checks":[{"id":"js_bundle","kind":"artifact","source":"trusted_verifier","profile":"art_js"}]}`,
		uuid.NewV4().String(), http.StatusCreated)
	var proj domain.Project
	if err := json.Unmarshal(projBody, &proj); err != nil {
		t.Fatal(err)
	}

	// Strict nested validation on POST /acp/v1/requests.
	request(t, h, http.MethodPost, "/acp/v1/requests",
		`{"project_id":"`+proj.ID+`","goal":"bad dup","acceptance_checks":[{"id":"c2","kind":"browser","profile":"p1","profile":"p2"}]}`,
		uuid.NewV4().String(), http.StatusBadRequest)
	request(t, h, http.MethodPost, "/acp/v1/requests",
		`{"project_id":"`+proj.ID+`","goal":"bad null","acceptance_checks":[{"id":"c2","kind":"browser","source":null,"profile":"p1"}]}`,
		uuid.NewV4().String(), http.StatusBadRequest)

	// 2. Criteria-bearing POST /acp/v1/requests receipt validates against OpenAPI WorkRequestReceipt!
	reqBody := request(t, h, http.MethodPost, "/acp/v1/requests",
		`{"project_id":"`+proj.ID+`","goal":"form with checks","protocol_version":"review_flow_v1","acceptance_checks":[{"id":"br_form","kind":"browser","source":"trusted_verifier","profile":"br1"}]}`,
		uuid.NewV4().String(), http.StatusOK)
	var req domain.Request
	if err := json.Unmarshal(reqBody, &req); err != nil {
		t.Fatal(err)
	}

	// 3. GET /acp/v1/requests/{id}/checks validates against RequestAcceptanceSnapshot!
	checksBody := request(t, h, http.MethodGet, "/acp/v1/requests/"+req.ID+"/checks?limit=10&waivers_limit=10", "", "", http.StatusOK)
	var snap domain.RequestAcceptanceSnapshot
	if err := json.Unmarshal(checksBody, &snap); err != nil {
		t.Fatal(err)
	}
	if snap.Criteria == nil || len(snap.Criteria.Checks) != 2 {
		t.Fatalf("expected 2 pinned criteria checks, got %+v", snap)
	}

	// 4. Emit an acceptance_check work_blocked event (via unserviced reconcile) and validate live OpenAPI responses!
	sha1 := seedAcceptanceContractBlockedRequest(t, s, proj, req.ID)

	// OpenAPI validation of GET /acp/v1/events, /v1/stats/requests/{id}, and /v1/overview while blocked!
	eventsBody := request(t, h, http.MethodGet, "/acp/v1/events?request_id="+req.ID, "", "", http.StatusOK)
	if !strings.Contains(string(eventsBody), `"block_source":"acceptance_check"`) {
		t.Fatalf("expected acceptance_check work_blocked event, got %s", eventsBody)
	}
	statsBody := request(t, h, http.MethodGet, "/v1/stats/requests/"+req.ID, "", "", http.StatusOK)
	if !strings.Contains(string(statsBody), `"kind":"acceptance_check_unavailable"`) {
		t.Fatalf("expected LiveBlocker.kind=acceptance_check_unavailable in stats request, got %s", statsBody)
	}
	ovBody := request(t, h, http.MethodGet, "/v1/overview", "", "", http.StatusOK)
	if !strings.Contains(string(ovBody), `"block_source":"acceptance_check"`) {
		t.Fatalf("expected acceptance_check blocker in overview, got %s", ovBody)
	}

	// 5. POST /acp/v1/requests/{id}/checks/{check}/waive supersedes signals and validates against OpenAPI!
	request(t, h, http.MethodPost, "/acp/v1/requests/"+req.ID+"/checks/br_form/waive",
		`{"criteria_version":1,"revision":"`+sha1+`","scope":"pilot","reason":"verified manually"}`,
		uuid.NewV4().String(), http.StatusOK)
	request(t, h, http.MethodPost, "/acp/v1/requests/"+req.ID+"/checks/js_bundle/waive",
		`{"criteria_version":1,"revision":"`+sha1+`","scope":"pilot","reason":"verified manually"}`,
		uuid.NewV4().String(), http.StatusOK)

	// 6. Validate superseded acceptance-check notifications, callbacks, and block reactions against OpenAPI!
	for _, ep := range []struct {
		name string
		path string
	}{
		{"notifications", "/acp/v1/notifications?request_id=" + req.ID},
		{"callbacks", "/acp/v1/callbacks?request_id=" + req.ID},
		{"block_reactions", "/acp/v1/block-reactions?request_id=" + req.ID},
	} {
		body := request(t, h, http.MethodGet, ep.path, "", "", http.StatusOK)
		if !strings.Contains(string(body), `"superseded_reason":"acceptance_checks_waived"`) {
			t.Fatalf("%s history missing acceptance_checks_waived superseded_reason: %s", ep.name, body)
		}
	}
}

func seedAcceptanceContractBlockedRequest(t *testing.T, s *store.Store, proj domain.Project, reqID string) string {
	t.Helper()
	if _, err := s.MutateRequest(t.Context(), store.RequestTarget{Action: "start", Actor: domain.Coordinator, RequestID: reqID}, uuid.NewV4().String(), store.RequestInput{}); err != nil {
		t.Fatal(err)
	}
	cardRes, err := s.MutateRequest(t.Context(), store.RequestTarget{Action: "add-card", Actor: domain.Coordinator, RequestID: reqID}, uuid.NewV4().String(), store.RequestInput{Title: "c1"})
	if err != nil {
		t.Fatal(err)
	}
	var card domain.RequestCard
	if err := json.Unmarshal(cardRes.Body, &card); err != nil {
		t.Fatal(err)
	}
	sha1 := strings.Repeat("a", 40)
	for _, step := range []struct {
		actor string
		in    store.RequestInput
	}{
		{card.ID, store.RequestInput{State: "development", ExpectedVersion: 1}},
		{card.ID, store.RequestInput{State: "review", ExpectedVersion: 2, Revision: sha1}},
		{domain.Coordinator, store.RequestInput{State: "review", ExpectedVersion: 3, ReviewAction: "accept", Reason: "ok"}},
	} {
		if _, err := s.MutateRequest(t.Context(), store.RequestTarget{Action: "move", Actor: step.actor, RequestID: reqID, CardID: card.ID}, uuid.NewV4().String(), step.in); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := s.PinRequestWorkspace(t.Context(), store.RequestWorkspace{
		RequestID:     reqID,
		ProjectRoot:   proj.RootPath,
		RepoCommonDir: filepath.Join(proj.RootPath, ".git"),
		BaseRevision:  strings.Repeat("0", 40),
		Branch:        store.RequestWorkspaceBranchPrefix + reqID,
		WorktreePath:  filepath.Join(t.TempDir(), "wt"),
		State:         store.RequestWorkspaceBinding,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.MarkRequestWorkspaceReady(t.Context(), reqID, store.RequestWorkspaceIdentity{
		WorktreeDev: "1", WorktreeIno: "2", GitFileDev: "3", GitFileIno: "4",
		AdminGitDir: filepath.Join(t.TempDir(), "admin"), AdminMarker: uuid.NewV4().String(),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PutNotificationBinding(t.Context(), reqID, uuid.NewV4().String(), store.PutNotificationBindingInput{
		Client: "agterm", SessionID: uuid.NewV4().String(),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PutCallbackBinding(t.Context(), reqID, uuid.NewV4().String(), store.PutCallbackBindingInput{
		Client: domain.CallbackClientCodex, ConversationID: uuid.NewV4().String(),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateBlockReactionBinding(t.Context(), reqID, uuid.NewV4().String(), store.CreateBlockReactionBindingInput{
		RecipientID: "triage-contract", TokenVerifier: strings.Repeat("a", 64),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.MutateRequest(t.Context(), store.RequestTarget{Action: "run-checks", Actor: domain.Coordinator, RequestID: reqID}, uuid.NewV4().String(), store.RequestInput{Revision: sha1}); err != nil {
		t.Fatal(err)
	}
	if err := s.ReconcileUnservicedAcceptanceChecks(t.Context(), map[string]bool{}); err != nil {
		t.Fatal(err)
	}
	return sha1
}
