package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

const deliveryTestOwnerToken = "delivery-owner-secret-token"

type apiTestDeliveryRecipient struct {
	mu    sync.Mutex
	calls []app.DeliveryTargetRequest
	fail  error
}

func (r *apiTestDeliveryRecipient) Deliver(_ context.Context, req app.DeliveryTargetRequest) (app.DeliveryTargetReceipt, error) {
	r.mu.Lock()
	r.calls = append(r.calls, req)
	fail := r.fail
	r.mu.Unlock()
	if fail != nil {
		return app.DeliveryTargetReceipt{}, fail
	}
	return app.DeliveryTargetReceipt{
		ExternalRef: string(req.Action) + ":" + req.VerifiedRevision[:12],
		Summary:     "test recipient applied",
	}, nil
}

func (r *apiTestDeliveryRecipient) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.calls)
}

func (r *apiTestDeliveryRecipient) setFail(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.fail = err
}

func runAPIGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	gitHome := t.TempDir()
	// #nosec G204 -- Test helper invokes git with fixed subcommands against a temporary repository.
	cmd := exec.CommandContext(t.Context(), "git", args...)
	cmd.Dir = dir
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + gitHome,
		"XDG_CONFIG_HOME=" + filepath.Join(gitHome, "config"),
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=" + os.DevNull,
		"GIT_AUTHOR_NAME=Artel Test",
		"GIT_AUTHOR_EMAIL=artel-test@example.invalid",
		"GIT_COMMITTER_NAME=Artel Test",
		"GIT_COMMITTER_EMAIL=artel-test@example.invalid",
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func initAPIGitRepo(t *testing.T) string {
	t.Helper()
	repo := filepath.Join(t.TempDir(), "repo")
	if err := os.MkdirAll(repo, 0o700); err != nil {
		t.Fatal(err)
	}
	runAPIGit(t, repo, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("hello\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runAPIGit(t, repo, "add", "README.md")
	runAPIGit(t, repo, "commit", "-m", "init")
	return repo
}

func doAPIRequestWithAuth(t *testing.T, h http.Handler, method, path, body, key, bearer, participant string, wantStatus int) []byte {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), method, path, bytes.NewBufferString(body))
	req.Host = "127.0.0.1:7331"
	req.Header.Set("Authorization", "Bearer "+bearer)
	if participant != "" {
		req.Header.Set("X-Artel-Participant", participant)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	req.Body = io.NopCloser(bytes.NewBufferString(body))
	checkContract(t, req, w)
	if w.Code != wantStatus {
		t.Fatalf("%s %s: status=%d want=%d body=%s", method, path, w.Code, wantStatus, w.Body.String())
	}
	return w.Body.Bytes()
}

func setupClosedAPIRequest(t *testing.T, s *store.Store, h http.Handler, repoDir, goal string) (projectID, requestID, coordToken, verifiedRev, worktreeDir string) {
	t.Helper()
	projBody := doAPIRequestWithAuth(t, h, http.MethodPost, "/v1/projects",
		`{"name":"DeliveryAPI","root_path":`+jsonQuote(t, repoDir)+`}`,
		uuid.NewV4().String(), deliveryTestOwnerToken, "", http.StatusCreated)
	var proj domain.Project
	if err := json.Unmarshal(projBody, &proj); err != nil {
		t.Fatal(err)
	}

	reqBody := doAPIRequestWithAuth(t, h, http.MethodPost, "/acp/v1/requests",
		`{"project_id":`+jsonQuote(t, proj.ID)+`,"goal":`+jsonQuote(t, goal)+`,"protocol_version":"review_flow_v1"}`,
		uuid.NewV4().String(), deliveryTestOwnerToken, "", http.StatusOK)
	var req domain.Request
	if err := json.Unmarshal(reqBody, &req); err != nil {
		t.Fatal(err)
	}

	credBody := doAPIRequestWithAuth(t, h, http.MethodGet, "/acp/v1/requests/"+req.ID+"/credentials/coordinator",
		"", "", deliveryTestOwnerToken, "", http.StatusOK)
	var coordCred app.RequestCredential
	if err := json.Unmarshal(credBody, &coordCred); err != nil {
		t.Fatal(err)
	}

	startBody := doAPIRequestWithAuth(t, h, http.MethodPost, "/acp/v1/requests/"+req.ID+"/start",
		`{}`, uuid.NewV4().String(), coordCred.Token, domain.Coordinator, http.StatusOK)
	var started domain.Request
	if err := json.Unmarshal(startBody, &started); err != nil {
		t.Fatal(err)
	}

	cardBody := doAPIRequestWithAuth(t, h, http.MethodPost, "/acp/v1/requests/"+req.ID+"/cards",
		`{"title":"Deliverable change"}`, uuid.NewV4().String(), coordCred.Token, domain.Coordinator, http.StatusOK)
	var card domain.RequestCard
	if err := json.Unmarshal(cardBody, &card); err != nil {
		t.Fatal(err)
	}

	devCredBody := doAPIRequestWithAuth(t, h, http.MethodGet, "/acp/v1/requests/"+req.ID+"/credentials/"+card.ID,
		"", "", deliveryTestOwnerToken, "", http.StatusOK)
	var devCred app.RequestCredential
	if err := json.Unmarshal(devCredBody, &devCred); err != nil {
		t.Fatal(err)
	}

	doAPIRequestWithAuth(t, h, http.MethodPost, "/acp/v1/requests/"+req.ID+"/cards/"+card.ID+"/transition",
		`{"state":"development","expected_version":1}`, uuid.NewV4().String(), devCred.Token, card.ID, http.StatusOK)

	if err := os.WriteFile(filepath.Join(started.Workspace.Path, "deliverable.txt"), []byte("ok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runAPIGit(t, started.Workspace.Path, "add", "deliverable.txt")
	runAPIGit(t, started.Workspace.Path, "commit", "-m", "verified deliverable")
	verifiedRev = runAPIGit(t, started.Workspace.Path, "rev-parse", "HEAD")

	doAPIRequestWithAuth(t, h, http.MethodPost, "/acp/v1/requests/"+req.ID+"/cards/"+card.ID+"/transition",
		`{"state":"review","expected_version":2,"revision":`+jsonQuote(t, verifiedRev)+`}`,
		uuid.NewV4().String(), devCred.Token, card.ID, http.StatusOK)
	doAPIRequestWithAuth(t, h, http.MethodPost, "/acp/v1/requests/"+req.ID+"/cards/"+card.ID+"/transition",
		`{"state":"review","review_action":"accept","expected_version":3,"reason":"verified"}`,
		uuid.NewV4().String(), coordCred.Token, domain.Coordinator, http.StatusOK)
	doAPIRequestWithAuth(t, h, http.MethodPost, "/acp/v1/requests/"+req.ID+"/close",
		`{"revision":`+jsonQuote(t, verifiedRev)+`,"verification":"tests green","summary":"Verified local commit."}`,
		uuid.NewV4().String(), coordCred.Token, domain.Coordinator, http.StatusOK)

	_ = s
	return proj.ID, req.ID, coordCred.Token, verifiedRev, started.Workspace.Path
}

func jsonQuote(t *testing.T, v string) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func mustUnmarshalJSON[T any](t *testing.T, raw []byte) T {
	t.Helper()
	var out T
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal JSON: %v\n%s", err, raw)
	}
	return out
}

func assertDeliveryAgentRejected(t *testing.T, h http.Handler, projectID, requestID, coordToken, verifiedRev string) {
	t.Helper()
	doAPIRequestWithAuth(t, h, http.MethodGet, "/v1/projects/"+projectID+"/delivery-policy", "", "", coordToken, domain.Coordinator, http.StatusUnauthorized)
	doAPIRequestWithAuth(t, h, http.MethodPut, "/v1/projects/"+projectID+"/delivery-policy", `{"expected_version":0,"publish_branch":true}`, uuid.NewV4().String(), coordToken, domain.Coordinator, http.StatusUnauthorized)
	doAPIRequestWithAuth(t, h, http.MethodGet, "/acp/v1/requests/"+requestID+"/delivery-policy", "", "", coordToken, domain.Coordinator, http.StatusUnauthorized)
	doAPIRequestWithAuth(t, h, http.MethodPut, "/acp/v1/requests/"+requestID+"/delivery-policy", `{"expected_version":0,"publish_branch":true}`, uuid.NewV4().String(), coordToken, domain.Coordinator, http.StatusUnauthorized)
	doAPIRequestWithAuth(t, h, http.MethodGet, "/acp/v1/requests/"+requestID+"/deliveries", "", "", coordToken, domain.Coordinator, http.StatusUnauthorized)
	doAPIRequestWithAuth(t, h, http.MethodPost, "/acp/v1/requests/"+requestID+"/deliveries", `{"action":"publish_branch","revision":`+jsonQuote(t, verifiedRev)+`}`, uuid.NewV4().String(), coordToken, domain.Coordinator, http.StatusUnauthorized)
}

func TestDeliveryPolicyHTTPContractAuthAndLifecycle(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "data")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	s, err := store.Open(t.Context(), filepath.Join(dataDir, "artel.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	ws := app.NewRequestWorkspaces(s, dataDir)
	recipient := &apiTestDeliveryRecipient{}
	deliverySvc := app.NewRevisionDeliveryService(s, ws, recipient)
	h := protectWorkFixture(t, s, deliveryTestOwnerToken, "127.0.0.1:7331", New(t.Context(), s, WithRequestWorkspaces(ws), WithRevisionDelivery(deliverySvc)))

	repoDir := initAPIGitRepo(t)
	projectID, requestID, coordToken, verifiedRev, _ := setupClosedAPIRequest(t, s, h, repoDir, "Push branch and create PR and release")

	assertDeliveryAgentRejected(t, h, projectID, requestID, coordToken, verifiedRev)
	if recipient.count() != 0 {
		t.Fatalf("agent attempts must never reach recipient, got %d", recipient.count())
	}

	projPol := mustUnmarshalJSON[domain.ProjectDeliveryPolicy](t,
		doAPIRequestWithAuth(t, h, http.MethodGet, "/v1/projects/"+projectID+"/delivery-policy", "", "", deliveryTestOwnerToken, "", http.StatusOK))
	if !projPol.Permissions.IsLocalOnly() || projPol.Version != 0 || projPol.RuntimeExternalDeliveryEnabled {
		t.Fatalf("unexpected default project policy: %+v", projPol)
	}
	doAPIRequestWithAuth(t, h, http.MethodPost, "/acp/v1/requests/"+requestID+"/deliveries",
		`{"action":"publish_branch","revision":`+jsonQuote(t, verifiedRev)+`}`,
		uuid.NewV4().String(), deliveryTestOwnerToken, "", http.StatusForbidden)

	doAPIRequestWithAuth(t, h, http.MethodPut, "/v1/projects/"+projectID+"/delivery-policy",
		`{"expected_version":0,"publish_branch":true,"create_pull_request":true}`,
		uuid.NewV4().String(), deliveryTestOwnerToken, "", http.StatusOK)
	doAPIRequestWithAuth(t, h, http.MethodPut, "/acp/v1/requests/"+requestID+"/delivery-policy",
		`{"expected_version":0,"merge_target_branch":true}`,
		uuid.NewV4().String(), deliveryTestOwnerToken, "", http.StatusConflict)
	reqPol := mustUnmarshalJSON[domain.RequestDeliveryPolicy](t,
		doAPIRequestWithAuth(t, h, http.MethodPut, "/acp/v1/requests/"+requestID+"/delivery-policy",
			`{"expected_version":0,"publish_branch":true,"create_pull_request":false}`,
			uuid.NewV4().String(), deliveryTestOwnerToken, "", http.StatusOK))
	if !reqPol.Effective.PublishBranch || reqPol.Effective.CreatePullRequest {
		t.Fatalf("unexpected effective policy: %+v", reqPol)
	}
	doAPIRequestWithAuth(t, h, http.MethodPost, "/acp/v1/requests/"+requestID+"/deliveries",
		`{"action":"create_pull_request","revision":`+jsonQuote(t, verifiedRev)+`}`,
		uuid.NewV4().String(), deliveryTestOwnerToken, "", http.StatusForbidden)
	if recipient.count() != 0 {
		t.Fatalf("disallowed actions must make 0 calls, got %d", recipient.count())
	}

	verifyHTTPLostResponseAndProductionLocalOnly(t, s, ws, h, recipient, projectID, requestID, verifiedRev)
}

func verifyHTTPLostResponseAndProductionLocalOnly(
	t *testing.T,
	s *store.Store,
	ws *app.RequestWorkspaces,
	h http.Handler,
	recipient *apiTestDeliveryRecipient,
	projectID, requestID, verifiedRev string,
) {
	t.Helper()
	recipient.setFail(app.ErrDeliveryResponseLost)
	unknownDel := mustUnmarshalJSON[domain.RevisionDelivery](t,
		doAPIRequestWithAuth(t, h, http.MethodPost, "/acp/v1/requests/"+requestID+"/deliveries",
			`{"action":"publish_branch","revision":`+jsonQuote(t, verifiedRev)+`}`,
			uuid.NewV4().String(), deliveryTestOwnerToken, "", http.StatusOK))
	if unknownDel.State != domain.RevisionDeliveryStateUnknown || unknownDel.UnknownReason != domain.RevisionDeliveryUnknownResponseLost || recipient.count() != 1 {
		t.Fatalf("expected unknown/response_lost and count=1, got %+v count=%d", unknownDel, recipient.count())
	}

	recipient.setFail(nil)
	doAPIRequestWithAuth(t, h, http.MethodPost, "/acp/v1/requests/"+requestID+"/deliveries",
		`{"action":"publish_branch","revision":`+jsonQuote(t, verifiedRev)+`}`,
		uuid.NewV4().String(), deliveryTestOwnerToken, "", http.StatusConflict)
	page := mustUnmarshalJSON[store.RevisionDeliveryPage](t,
		doAPIRequestWithAuth(t, h, http.MethodGet, "/acp/v1/requests/"+requestID+"/deliveries", "", "", deliveryTestOwnerToken, "", http.StatusOK))
	detail := mustUnmarshalJSON[domain.RevisionDeliveryDetail](t,
		doAPIRequestWithAuth(t, h, http.MethodGet, "/acp/v1/requests/"+requestID+"/deliveries/"+unknownDel.ID, "", "", deliveryTestOwnerToken, "", http.StatusOK))
	if len(page.Deliveries) != 1 || detail.Recovery == nil || len(detail.Attempts) != 1 {
		t.Fatalf("unexpected deliveries page/detail: %+v %+v", page, detail)
	}

	resolved := mustUnmarshalJSON[domain.RevisionDelivery](t,
		doAPIRequestWithAuth(t, h, http.MethodPost, "/acp/v1/requests/"+requestID+"/deliveries/"+unknownDel.ID+"/resolve",
			`{"expected_version":2,"resolution":"confirm_succeeded","reason":"Verified branch on test recipient","external_ref":"refs/heads/artel/request/`+requestID+`"}`,
			uuid.NewV4().String(), deliveryTestOwnerToken, "", http.StatusOK))
	if resolved.State != domain.RevisionDeliveryStateSucceeded {
		t.Fatalf("expected succeeded after reconciliation, got %+v", resolved)
	}
	doAPIRequestWithAuth(t, h, http.MethodPost, "/acp/v1/requests/"+requestID+"/deliveries",
		`{"action":"publish_branch","revision":`+jsonQuote(t, verifiedRev)+`}`,
		uuid.NewV4().String(), deliveryTestOwnerToken, "", http.StatusConflict)
	if recipient.count() != 1 {
		t.Fatalf("reconciled delivery must not re-invoke recipient, got %d", recipient.count())
	}

	prodH := protectWorkFixture(t, s, deliveryTestOwnerToken, "127.0.0.1:7331", New(t.Context(), s, WithRequestWorkspaces(ws)))
	doAPIRequestWithAuth(t, prodH, http.MethodPut, "/v1/projects/"+projectID+"/delivery-policy",
		`{"expected_version":1,"release":true}`, uuid.NewV4().String(), deliveryTestOwnerToken, "", http.StatusOK)
	doAPIRequestWithAuth(t, prodH, http.MethodPost, "/acp/v1/requests/"+requestID+"/deliveries",
		`{"action":"release","revision":`+jsonQuote(t, verifiedRev)+`}`,
		uuid.NewV4().String(), deliveryTestOwnerToken, "", http.StatusConflict)
	report := mustUnmarshalJSON[app.ProjectReadinessReport](t,
		doAPIRequestWithAuth(t, prodH, http.MethodGet, "/v1/projects/"+projectID+"/readiness", "", "", deliveryTestOwnerToken, "", http.StatusOK))
	if report.DeliveryBoundary.Scope != domain.RuntimeDeliveryScopeLocal || !slices.Contains(report.DeliveryBoundary.Disallowed, "git_push") {
		t.Fatalf("readiness must truthfully report local-only runtime delivery boundary: %+v", report.DeliveryBoundary)
	}
}

func TestDeliveryPolicyHTTPIdempotencyReplayConflictsAndConcurrency(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "data")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(dataDir, "artel.sqlite")
	s, err := store.Open(t.Context(), dbPath)
	if err != nil {
		t.Fatal(err)
	}

	ws := app.NewRequestWorkspaces(s, dataDir)
	recipient := &apiTestDeliveryRecipient{}
	h := protectWorkFixture(t, s, deliveryTestOwnerToken, "127.0.0.1:7331", New(t.Context(), s, WithRequestWorkspaces(ws), WithRevisionDelivery(app.NewRevisionDeliveryService(s, ws, recipient))))
	projectID, requestID, _, verifiedRev, _ := setupClosedAPIRequest(t, s, h, initAPIGitRepo(t), "Test HTTP idempotency")

	doAPIRequestWithAuth(t, h, http.MethodPut, "/v1/projects/"+projectID+"/delivery-policy",
		`{"expected_version":0,"publish_branch":true,"create_pull_request":true,"merge_target_branch":true}`,
		uuid.NewV4().String(), deliveryTestOwnerToken, "", http.StatusOK)

	// 1. not_applied: same key replays saved not_applied receipt with 0 extra calls;
	// reusing key for another allowed action gives 409; new key executes and succeeds.
	notAppliedKey := uuid.NewV4().String()
	recipient.setFail(&app.DeliveryNotAppliedError{Reason: "pre_dispatch_rejected"})
	pubBody := `{"action":"publish_branch","revision":` + jsonQuote(t, verifiedRev) + `}`
	firstNA := doAPIRequestWithAuth(t, h, http.MethodPost, "/acp/v1/requests/"+requestID+"/deliveries", pubBody, notAppliedKey, deliveryTestOwnerToken, "", http.StatusOK)
	recipient.setFail(nil)
	replayNA := doAPIRequestWithAuth(t, h, http.MethodPost, "/acp/v1/requests/"+requestID+"/deliveries", pubBody, notAppliedKey, deliveryTestOwnerToken, "", http.StatusOK)
	if string(replayNA) != string(firstNA) || mustUnmarshalJSON[domain.RevisionDelivery](t, replayNA).State != domain.RevisionDeliveryStateNotApplied || recipient.count() != 1 {
		t.Fatalf("expected verbatim not_applied replay with count=1, got %s count=%d", replayNA, recipient.count())
	}
	doAPIRequestWithAuth(t, h, http.MethodPost, "/acp/v1/requests/"+requestID+"/deliveries",
		`{"action":"create_pull_request","revision":`+jsonQuote(t, verifiedRev)+`}`, notAppliedKey, deliveryTestOwnerToken, "", http.StatusConflict)
	if recipient.count() != 1 {
		t.Fatalf("mismatched body on reused key must make 0 calls, got %d", recipient.count())
	}

	// 2. succeeded: new key runs publish_branch, same key replays succeeded verbatim,
	// different body with same key gives 409.
	succKey := uuid.NewV4().String()
	firstSucc := doAPIRequestWithAuth(t, h, http.MethodPost, "/acp/v1/requests/"+requestID+"/deliveries", pubBody, succKey, deliveryTestOwnerToken, "", http.StatusOK)
	replaySucc := doAPIRequestWithAuth(t, h, http.MethodPost, "/acp/v1/requests/"+requestID+"/deliveries", pubBody, succKey, deliveryTestOwnerToken, "", http.StatusOK)
	if string(replaySucc) != string(firstSucc) || mustUnmarshalJSON[domain.RevisionDelivery](t, replaySucc).State != domain.RevisionDeliveryStateSucceeded || recipient.count() != 2 {
		t.Fatalf("expected verbatim succeeded replay with count=2, got %s count=%d", replaySucc, recipient.count())
	}
	doAPIRequestWithAuth(t, h, http.MethodPost, "/acp/v1/requests/"+requestID+"/deliveries",
		`{"action":"create_pull_request","revision":`+jsonQuote(t, verifiedRev)+`}`, succKey, deliveryTestOwnerToken, "", http.StatusConflict)

	// 3. unknown + restart: same key replays unknown verbatim across daemon restart,
	// different allowed action with same key gives 409.
	verifyHTTPUnknownIdempotencyAcrossRestartAndConcurrency(t, s, dbPath, dataDir, h, recipient, requestID, verifiedRev)
}

func verifyHTTPUnknownIdempotencyAcrossRestartAndConcurrency(
	t *testing.T,
	s *store.Store,
	dbPath, dataDir string,
	h http.Handler,
	recipient *apiTestDeliveryRecipient,
	requestID, verifiedRev string,
) {
	t.Helper()
	unkKey := uuid.NewV4().String()
	prBody := `{"action":"create_pull_request","revision":` + jsonQuote(t, verifiedRev) + `}`
	recipient.setFail(app.ErrDeliveryResponseLost)
	firstUnk := doAPIRequestWithAuth(t, h, http.MethodPost, "/acp/v1/requests/"+requestID+"/deliveries", prBody, unkKey, deliveryTestOwnerToken, "", http.StatusOK)
	recipient.setFail(nil)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	restarted, err := store.Open(t.Context(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = restarted.Close() }()
	if err := restarted.RecoverACP(t.Context()); err != nil {
		t.Fatal(err)
	}
	ws2 := app.NewRequestWorkspaces(restarted, dataDir)
	h2 := protectWorkFixture(t, restarted, deliveryTestOwnerToken, "127.0.0.1:7331", New(t.Context(), restarted, WithRequestWorkspaces(ws2), WithRevisionDelivery(app.NewRevisionDeliveryService(restarted, ws2, recipient))))

	replayUnk := doAPIRequestWithAuth(t, h2, http.MethodPost, "/acp/v1/requests/"+requestID+"/deliveries", prBody, unkKey, deliveryTestOwnerToken, "", http.StatusOK)
	if string(replayUnk) != string(firstUnk) || recipient.count() != 3 {
		t.Fatalf("expected verbatim unknown replay across restart with count=3, got %s count=%d", replayUnk, recipient.count())
	}
	doAPIRequestWithAuth(t, h2, http.MethodPost, "/acp/v1/requests/"+requestID+"/deliveries",
		`{"action":"merge_target_branch","revision":`+jsonQuote(t, verifiedRev)+`}`, unkKey, deliveryTestOwnerToken, "", http.StatusConflict)

	// 4. Concurrent HTTP requests on merge_target_branch (same key) execute target strictly once.
	mergeKey := uuid.NewV4().String()
	mergeBody := `{"action":"merge_target_branch","revision":` + jsonQuote(t, verifiedRev) + `}`
	var wg sync.WaitGroup
	codes := make([]int, 2)
	for i := range 2 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/acp/v1/requests/"+requestID+"/deliveries", bytes.NewBufferString(mergeBody))
			req.Host = "127.0.0.1:7331"
			req.Header.Set("Authorization", "Bearer "+deliveryTestOwnerToken)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Idempotency-Key", mergeKey)
			w := httptest.NewRecorder()
			h2.ServeHTTP(w, req)
			codes[idx] = w.Code
		}(i)
	}
	wg.Wait()
	if recipient.count() != 4 {
		t.Fatalf("concurrent same-key deliveries must invoke target strictly once (total count=4), got %d codes=%v", recipient.count(), codes)
	}
	for _, c := range codes {
		if c != http.StatusOK && c != http.StatusConflict {
			t.Fatalf("unexpected concurrent HTTP status %d (codes=%v)", c, codes)
		}
	}
}

func TestCreateRequestStrictNestedDeliveryLimit(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "data")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	s, err := store.Open(t.Context(), filepath.Join(dataDir, "artel.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	ws := app.NewRequestWorkspaces(s, dataDir)
	h := protectWorkFixture(t, s, deliveryTestOwnerToken, "127.0.0.1:7331", New(t.Context(), s, WithRequestWorkspaces(ws)))
	repoDir := initAPIGitRepo(t)
	proj := mustUnmarshalJSON[domain.Project](t, doAPIRequestWithAuth(t, h, http.MethodPost, "/v1/projects",
		`{"name":"StrictLimit","root_path":`+jsonQuote(t, repoDir)+`}`, uuid.NewV4().String(), deliveryTestOwnerToken, "", http.StatusCreated))
	doAPIRequestWithAuth(t, h, http.MethodPut, "/v1/projects/"+proj.ID+"/delivery-policy",
		`{"expected_version":0,"publish_branch":true,"create_pull_request":true}`, uuid.NewV4().String(), deliveryTestOwnerToken, "", http.StatusOK)

	badLimits := []string{
		`{"publish_branch":false,"publish_branch":true}`,
		`{"PUBLISH_BRANCH":true}`,
		`{"publish_branch":false,"PUBLISH_BRANCH":true}`,
		`{"publish_branch":null}`,
		`{"unknown_flag":true}`,
		`{"publish_branch":"true"}`,
		`{"publish_branch":1}`,
		`[]`,
		`true`,
		`null`,
	}
	for _, bad := range badLimits {
		body := `{"project_id":` + jsonQuote(t, proj.ID) + `,"goal":"Strict JSON check","delivery_limit":` + bad + `}`
		doAPIRequestWithAuth(t, h, http.MethodPost, "/acp/v1/requests", body, uuid.NewV4().String(), deliveryTestOwnerToken, "", http.StatusBadRequest)
	}

	// Confirm ZERO requests were created by any rejected payload.
	listRaw := doAPIRequestWithAuth(t, h, http.MethodGet, "/acp/v1/requests?project_id="+proj.ID, "", "", deliveryTestOwnerToken, "", http.StatusOK)
	var page store.RequestPage
	if err := json.Unmarshal(listRaw, &page); err != nil || len(page.Items) != 0 {
		t.Fatalf("rejected delivery_limit payloads must create 0 requests, got %s err=%v", listRaw, err)
	}

	// Valid strict narrowing succeeds and applies cleanly.
	validBody := `{"project_id":` + jsonQuote(t, proj.ID) + `,"goal":"Valid narrowing","delivery_limit":{"publish_branch":true,"create_pull_request":false}}`
	req := mustUnmarshalJSON[domain.Request](t, doAPIRequestWithAuth(t, h, http.MethodPost, "/acp/v1/requests", validBody, uuid.NewV4().String(), deliveryTestOwnerToken, "", http.StatusOK))
	pol := mustUnmarshalJSON[domain.RequestDeliveryPolicy](t, doAPIRequestWithAuth(t, h, http.MethodGet, "/acp/v1/requests/"+req.ID+"/delivery-policy", "", "", deliveryTestOwnerToken, "", http.StatusOK))
	if !pol.Effective.PublishBranch || pol.Effective.CreatePullRequest {
		t.Fatalf("expected valid delivery_limit narrowing applied, got %+v", pol)
	}
}
