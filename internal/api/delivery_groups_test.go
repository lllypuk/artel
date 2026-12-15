package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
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

type apiTestGroupRecipient struct {
	mu      sync.Mutex
	calls   []app.DeliveryUnitTargetRequest
	applied map[string]string
	failOn  map[string]error
	inspect map[string]app.DeliveryUnitLookupResult
}

func newAPITestGroupRecipient() *apiTestGroupRecipient {
	return &apiTestGroupRecipient{
		applied: map[string]string{},
		failOn:  map[string]error{},
		inspect: map[string]app.DeliveryUnitLookupResult{},
	}
}

func (r *apiTestGroupRecipient) DeliverUnit(_ context.Context, req app.DeliveryUnitTargetRequest) (app.DeliveryTargetReceipt, error) {
	r.mu.Lock()
	r.calls = append(r.calls, req)
	key := req.UnitKey + ":" + string(req.Action)
	fail := r.failOn[key]
	delete(r.failOn, key)
	ref := "pr:" + req.UnitKey + ":" + req.AssembledRevision[:12]
	if fail != nil {
		// Simulate lost response after target already applied PR externally when error is context.DeadlineExceeded.
		if errors.Is(fail, context.DeadlineExceeded) {
			r.applied[key] = ref
			r.inspect[key] = app.DeliveryUnitLookupResult{
				Status:      app.DeliveryUnitLookupConfirmedApplied,
				ExternalRef: ref,
				Reason:      "confirmed existing PR on test recipient after response loss",
			}
		}
		r.mu.Unlock()
		return app.DeliveryTargetReceipt{}, fail
	}
	r.applied[key] = ref
	r.inspect[key] = app.DeliveryUnitLookupResult{
		Status:      app.DeliveryUnitLookupConfirmedApplied,
		ExternalRef: ref,
		Reason:      "confirmed existing PR on test recipient",
	}
	r.mu.Unlock()
	return app.DeliveryTargetReceipt{ExternalRef: ref, Summary: "test recipient created PR"}, nil
}

func (r *apiTestGroupRecipient) InspectUnitDelivery(_ context.Context, req app.DeliveryUnitLookupRequest) (app.DeliveryUnitLookupResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	key := req.UnitKey + ":" + string(req.Action)
	if res, ok := r.inspect[key]; ok {
		return res, nil
	}
	return app.DeliveryUnitLookupResult{
		Status: app.DeliveryUnitLookupConfirmedNotApplied,
		Reason: "no matching PR found on test recipient",
	}, nil
}

func (r *apiTestGroupRecipient) countForUnit(unitKey string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, c := range r.calls {
		if c.UnitKey == unitKey {
			n++
		}
	}
	return n
}

func (r *apiTestGroupRecipient) totalCalls() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.calls)
}

type apiTestUnitVerifier struct {
	checkPassed bool
	reviewPass  bool
}

func (v apiTestUnitVerifier) RunChecks(_ context.Context, req app.DeliveryUnitVerifyRequest) (app.DeliveryUnitCheckOutcome, error) {
	return app.DeliveryUnitCheckOutcome{
		Passed:  v.checkPassed,
		Summary: "test checks on " + req.AssembledRevision[:12],
	}, nil
}

func (v apiTestUnitVerifier) RunReview(_ context.Context, req app.DeliveryUnitVerifyRequest) (app.DeliveryUnitReviewOutcome, error) {
	if !v.reviewPass {
		return app.DeliveryUnitReviewOutcome{Passed: false, Summary: "review failed"}, nil
	}
	return app.DeliveryUnitReviewOutcome{
		Passed:    true,
		ReviewRef: "revmux:" + req.AssembledRevision[:12],
		Summary:   "test revmux passed",
	}, nil
}

type apiDeliveryGroupEnv struct {
	t         *testing.T
	store     *store.Store
	ws        *app.RequestWorkspaces
	handler   http.Handler
	repo      string
	projectID string
	recipient *apiTestGroupRecipient
}

func newAPIDeliveryGroupEnv(t *testing.T, withTestTarget, withVerifier bool) *apiDeliveryGroupEnv {
	t.Helper()
	repo := initAPIGitRepo(t)
	s, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "artel.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	ws := app.NewRequestWorkspaces(s, s.DataDir())

	var recipient *apiTestGroupRecipient
	var opts []Option
	opts = append(opts, WithRequestWorkspaces(ws))
	if withTestTarget || withVerifier {
		var svcOpts []app.DeliveryGroupServiceOption
		if withTestTarget {
			recipient = newAPITestGroupRecipient()
			svcOpts = append(svcOpts, app.WithDeliveryUnitTarget(recipient))
		}
		if withVerifier {
			v := apiTestUnitVerifier{checkPassed: true, reviewPass: true}
			svcOpts = append(svcOpts, app.WithDeliveryUnitCheckRunner(v), app.WithDeliveryUnitReviewRunner(v))
		}
		opts = append(opts, WithDeliveryGroups(app.NewDeliveryGroupService(s, ws, svcOpts...)))
	}
	h := Protect(deliveryTestOwnerToken, "127.0.0.1:7331", New(t.Context(), s, opts...))

	body := doAPIRequestWithAuth(t, h, http.MethodPost, "/v1/projects",
		`{"name":"GroupProj","root_path":"`+repo+`","review_mode":"coordinator"}`,
		uuid.NewV4().String(), deliveryTestOwnerToken, "", 201)
	var proj domain.Project
	if err := json.Unmarshal(body, &proj); err != nil {
		t.Fatal(err)
	}
	return &apiDeliveryGroupEnv{
		t:         t,
		store:     s,
		ws:        ws,
		handler:   h,
		repo:      repo,
		projectID: proj.ID,
		recipient: recipient,
	}
}

func (e *apiDeliveryGroupEnv) ownerDo(method, path, body, key string, wantStatus int) []byte {
	e.t.Helper()
	return doAPIRequestWithAuth(e.t, e.handler, method, path, body, key, deliveryTestOwnerToken, "", wantStatus)
}

func (e *apiDeliveryGroupEnv) createAcceptedRequest(goal, fileName, content string) (reqID, rev string) {
	e.t.Helper()
	createBody := e.ownerDo(http.MethodPost, "/acp/v1/requests",
		`{"project_id":"`+e.projectID+`","goal":"`+goal+`"}`, uuid.NewV4().String(), 200)
	var req domain.Request
	if err := json.Unmarshal(createBody, &req); err != nil {
		e.t.Fatal(err)
	}
	coordCred := e.issueCredential(req.ID, "coordinator")
	startBody := doAPIRequestWithAuth(e.t, e.handler, http.MethodPost, "/acp/v1/requests/"+req.ID+"/start",
		`{}`, uuid.NewV4().String(), coordCred.Token, coordCred.Participant, 200)
	if err := json.Unmarshal(startBody, &req); err != nil {
		e.t.Fatal(err)
	}
	cardBody := doAPIRequestWithAuth(e.t, e.handler, http.MethodPost, "/acp/v1/requests/"+req.ID+"/cards",
		`{"title":"Implement `+fileName+`"}`, uuid.NewV4().String(), coordCred.Token, coordCred.Participant, 200)
	var card domain.RequestCard
	if err := json.Unmarshal(cardBody, &card); err != nil {
		e.t.Fatal(err)
	}
	devCred := e.issueCredential(req.ID, card.ID)
	doAPIRequestWithAuth(e.t, e.handler, http.MethodPost, "/acp/v1/requests/"+req.ID+"/cards/"+card.ID+"/transition",
		`{"state":"development","expected_version":1}`, uuid.NewV4().String(), devCred.Token, devCred.Participant, 200)
	if err := os.WriteFile(filepath.Join(req.Workspace.Path, fileName), []byte(content), 0o600); err != nil {
		e.t.Fatal(err)
	}
	runAPIGit(e.t, req.Workspace.Path, "add", fileName)
	runAPIGit(e.t, req.Workspace.Path, "commit", "-m", "change "+fileName)
	rev = runAPIGit(e.t, req.Workspace.Path, "rev-parse", "HEAD")
	doAPIRequestWithAuth(e.t, e.handler, http.MethodPost, "/acp/v1/requests/"+req.ID+"/cards/"+card.ID+"/transition",
		`{"state":"review","expected_version":2,"revision":"`+rev+`"}`, uuid.NewV4().String(), devCred.Token, devCred.Participant, 200)
	doAPIRequestWithAuth(e.t, e.handler, http.MethodPost, "/acp/v1/requests/"+req.ID+"/cards/"+card.ID+"/transition",
		`{"state":"done","expected_version":3,"reason":"accepted"}`, uuid.NewV4().String(), coordCred.Token, coordCred.Participant, 200)
	doAPIRequestWithAuth(e.t, e.handler, http.MethodPost, "/acp/v1/requests/"+req.ID+"/close",
		`{"revision":"`+rev+`","verification":"local tests passed","summary":"Completed `+fileName+`"}`,
		uuid.NewV4().String(), coordCred.Token, coordCred.Participant, 200)
	return req.ID, rev
}

func (e *apiDeliveryGroupEnv) createBlockedRequest(goal string) (reqID string, coordCred, devCred app.RequestCredential) {
	e.t.Helper()
	createBody := e.ownerDo(http.MethodPost, "/acp/v1/requests",
		`{"project_id":"`+e.projectID+`","goal":"`+goal+`"}`, uuid.NewV4().String(), 200)
	var req domain.Request
	if err := json.Unmarshal(createBody, &req); err != nil {
		e.t.Fatal(err)
	}
	coordCred = e.issueCredential(req.ID, "coordinator")
	doAPIRequestWithAuth(e.t, e.handler, http.MethodPost, "/acp/v1/requests/"+req.ID+"/start",
		`{}`, uuid.NewV4().String(), coordCred.Token, coordCred.Participant, 200)
	cardBody := doAPIRequestWithAuth(e.t, e.handler, http.MethodPost, "/acp/v1/requests/"+req.ID+"/cards",
		`{"title":"Pending card"}`, uuid.NewV4().String(), coordCred.Token, coordCred.Participant, 200)
	var card domain.RequestCard
	if err := json.Unmarshal(cardBody, &card); err != nil {
		e.t.Fatal(err)
	}
	devCred = e.issueCredential(req.ID, card.ID)
	doAPIRequestWithAuth(e.t, e.handler, http.MethodPost, "/acp/v1/requests/"+req.ID+"/decisions",
		`{"question":"Need product choice","scope":"delivery","options":["opt1","opt2"],"recommendation":"opt1"}`,
		uuid.NewV4().String(), coordCred.Token, coordCred.Participant, 200)
	return req.ID, coordCred, devCred
}

func (e *apiDeliveryGroupEnv) issueCredential(reqID, participant string) app.RequestCredential {
	e.t.Helper()
	raw := e.ownerDo(http.MethodGet, "/acp/v1/requests/"+reqID+"/credentials/"+participant, "", "", 200)
	var cred app.RequestCredential
	if err := json.Unmarshal(raw, &cred); err != nil {
		e.t.Fatal(err)
	}
	return cred
}

func (e *apiDeliveryGroupEnv) enablePRPermissions(expectedVersion int64) {
	e.t.Helper()
	e.ownerDo(http.MethodPut, "/v1/projects/"+e.projectID+"/delivery-policy",
		`{"expected_version":`+jsonNumber(expectedVersion)+`,"publish_branch":true,"create_pull_request":true}`,
		uuid.NewV4().String(), 200)
}

func (e *apiDeliveryGroupEnv) mainHead() string {
	e.t.Helper()
	return runAPIGit(e.t, e.repo, "rev-parse", "refs/heads/main")
}

func jsonNumber(v int64) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// Observable failure: A coordinator or developer grant gains cross-request access
// or mutates delivery group policies/decisions, OR a client forges verification
// success flags over HTTP, OR default local-only mode fabricates delivery links.
func TestDeliveryGroupsAuthGrantIsolationAndClientFlagRejection(t *testing.T) {
	env := newAPIDeliveryGroupEnv(t, false, false)
	reqA, _ := env.createAcceptedRequest("Feature A", "a.txt", "alpha\n")
	reqB, coordCred, devCred := env.createBlockedRequest("Feature B")

	// Create a second project + request to test cross-project rejection.
	otherRepo := initAPIGitRepo(t)
	otherProjBody := env.ownerDo(http.MethodPost, "/v1/projects",
		`{"name":"OtherProj","root_path":"`+otherRepo+`","review_mode":"coordinator"}`, uuid.NewV4().String(), 201)
	var otherProj domain.Project
	if err := json.Unmarshal(otherProjBody, &otherProj); err != nil {
		t.Fatal(err)
	}
	otherReqBody := env.ownerDo(http.MethodPost, "/acp/v1/requests",
		`{"project_id":"`+otherProj.ID+`","goal":"Other"}`, uuid.NewV4().String(), 200)
	var otherReq domain.Request
	if err := json.Unmarshal(otherReqBody, &otherReq); err != nil {
		t.Fatal(err)
	}

	// Default project grouping policy is auto with all 3 modes.
	polRaw := env.ownerDo(http.MethodGet, "/v1/projects/"+env.projectID+"/delivery-grouping-policy", "", "", 200)
	var pol domain.ProjectDeliveryGroupingPolicy
	if err := json.Unmarshal(polRaw, &pol); err != nil {
		t.Fatal(err)
	}
	if pol.DefaultMode != domain.DeliveryGroupingModeAuto || pol.RuntimeExternalDeliveryEnabled || pol.RuntimeDeliveryScope != domain.RuntimeDeliveryScopeLocal {
		t.Fatalf("unexpected default grouping policy: %+v", pol)
	}

	// Narrow project grouping policy to auto + separate_prs (forbidding single_pr).
	env.ownerDo(http.MethodPut, "/v1/projects/"+env.projectID+"/delivery-grouping-policy",
		`{"expected_version":0,"default_mode":"auto","allowed_modes":["auto","separate_prs"]}`,
		uuid.NewV4().String(), 200)

	// Disallowed mode single_pr rejected with 409; cross-project membership rejected with 409.
	env.ownerDo(http.MethodPost, "/acp/v1/projects/"+env.projectID+"/delivery-groups",
		`{"selection_kind":"goal","goal":"Single","requested_mode":"single_pr","members":[{"request_id":"`+reqA+`"}]}`,
		uuid.NewV4().String(), 409)
	env.ownerDo(http.MethodPost, "/acp/v1/projects/"+env.projectID+"/delivery-groups",
		`{"selection_kind":"request_list","members":[{"request_id":"`+reqA+`"},{"request_id":"`+otherReq.ID+`"}]}`,
		uuid.NewV4().String(), 409)

	// Create auto group bounded by goal.
	grpRaw := env.ownerDo(http.MethodPost, "/acp/v1/projects/"+env.projectID+"/delivery-groups",
		`{"selection_kind":"goal","goal":"Ship A and B","members":[{"request_id":"`+reqA+`"},{"request_id":"`+reqB+`"}]}`,
		uuid.NewV4().String(), 200)
	var group domain.DeliveryGroupDetail
	if err := json.Unmarshal(grpRaw, &group); err != nil {
		t.Fatal(err)
	}
	if group.Status != domain.DeliveryGroupStatusAwaitingDecision {
		t.Fatalf("expected awaiting_decision, got %s", group.Status)
	}

	// Decision without explanation rejected (400); strategy single_pr exceeding project bounds rejected (409).
	env.ownerDo(http.MethodPost, "/acp/v1/delivery-groups/"+group.Group.ID+"/decision",
		`{"expected_version":1,"decided_by":"agent","agent_label":"coordinator","strategy":"separate_prs","explanation":"   "}`,
		uuid.NewV4().String(), 400)
	env.ownerDo(http.MethodPost, "/acp/v1/delivery-groups/"+group.Group.ID+"/decision",
		`{"expected_version":1,"decided_by":"agent","agent_label":"coordinator","strategy":"single_pr","explanation":"Trying to bypass project rules"}`,
		uuid.NewV4().String(), 409)

	// Valid explained agent decision succeeds under owner credential.
	decRaw := env.ownerDo(http.MethodPost, "/acp/v1/delivery-groups/"+group.Group.ID+"/decision",
		`{"expected_version":1,"decided_by":"agent","agent_label":"coordinator","strategy":"separate_prs","explanation":"Independent features can ship and roll back separately"}`,
		uuid.NewV4().String(), 200)
	if err := json.Unmarshal(decRaw, &group); err != nil {
		t.Fatal(err)
	}
	if len(group.Units) != 2 || group.Group.DecisionSource != domain.DeliveryDecisionSourceAgent || group.Group.DecisionAgentLabel != "coordinator" {
		t.Fatalf("unexpected decided group: %+v", group.Group)
	}
	unitA := group.Units[0].Unit

	// Prepare locally (only A prepares; B is blocked).
	prepRaw := env.ownerDo(http.MethodPost, "/acp/v1/delivery-groups/"+group.Group.ID+"/prepare",
		`{}`, uuid.NewV4().String(), 200)
	var prep app.PrepareDeliveryGroupReport
	if err := json.Unmarshal(prepRaw, &prep); err != nil {
		t.Fatal(err)
	}
	if prep.Group.Status != domain.DeliveryGroupStatusPartialReady {
		t.Fatalf("expected partial_ready, got %s", prep.Group.Status)
	}
	unitA = prep.Group.Units[0].Unit

	// Client-supplied fake verification flags MUST be rejected with HTTP 400.
	env.ownerDo(http.MethodPost, "/acp/v1/delivery-groups/"+group.Group.ID+"/units/"+unitA.ID+"/verify",
		`{"expected_version":`+jsonNumber(unitA.Version)+`,"checks_passed":true}`, uuid.NewV4().String(), 400)
	env.ownerDo(http.MethodPost, "/acp/v1/delivery-groups/"+group.Group.ID+"/units/"+unitA.ID+"/verify",
		`{"expected_version":`+jsonNumber(unitA.Version)+`,"review_passed":true,"review_ref":"fake-ref"}`, uuid.NewV4().String(), 400)

	// Default production daemon has no check runner and no external target -> fails closed with HTTP 409 and zero links.
	env.ownerDo(http.MethodPost, "/acp/v1/delivery-groups/"+group.Group.ID+"/units/"+unitA.ID+"/verify",
		`{"expected_version":`+jsonNumber(unitA.Version)+`}`, uuid.NewV4().String(), 409)
	env.enablePRPermissions(0)
	env.ownerDo(http.MethodPost, "/acp/v1/delivery-groups/"+group.Group.ID+"/deliveries",
		`{"action":"create_pull_request"}`, uuid.NewV4().String(), 409)
	env.ownerDo(http.MethodPost, "/acp/v1/delivery-groups/"+group.Group.ID+"/units/"+unitA.ID+"/deliveries",
		`{"action":"create_pull_request","base_revision":"`+unitA.BaseRevision+`","assembled_revision":"`+unitA.AssembledRevision+`"}`,
		uuid.NewV4().String(), 409)

	// Re-check show: still zero links (never fabricated).
	showRaw := env.ownerDo(http.MethodGet, "/acp/v1/delivery-groups/"+group.Group.ID, "", "", 200)
	var liveGroup domain.DeliveryGroupDetail
	if err := json.Unmarshal(showRaw, &liveGroup); err != nil {
		t.Fatal(err)
	}
	if len(liveGroup.Units[0].Links) != 0 {
		t.Fatalf("expected zero links in local-only mode, got %+v", liveGroup.Units[0].Links)
	}

	// Single-request grants (coordinator, developer) and owner+participant/claim MUST be rejected with 401 on ALL 16 endpoints.
	fakeDelID := uuid.NewV4().String()
	endpoints := []struct{ method, path, body string }{
		{http.MethodGet, "/v1/projects/" + env.projectID + "/delivery-grouping-policy", ""},
		{http.MethodPut, "/v1/projects/" + env.projectID + "/delivery-grouping-policy", `{"expected_version":1,"default_mode":"auto","allowed_modes":["auto"]}`},
		{http.MethodGet, "/acp/v1/projects/" + env.projectID + "/delivery-groups", ""},
		{http.MethodPost, "/acp/v1/projects/" + env.projectID + "/delivery-groups", `{"selection_kind":"request_list","members":[{"request_id":"` + reqA + `"}]}`},
		{http.MethodGet, "/acp/v1/delivery-groups/" + group.Group.ID, ""},
		{http.MethodGet, "/acp/v1/delivery-groups/" + group.Group.ID + "/git", ""},
		{http.MethodPost, "/acp/v1/delivery-groups/" + group.Group.ID + "/decision", `{"expected_version":2,"decided_by":"owner","strategy":"separate_prs","explanation":"no"}`},
		{http.MethodPost, "/acp/v1/delivery-groups/" + group.Group.ID + "/prepare", `{}`},
		{http.MethodPost, "/acp/v1/delivery-groups/" + group.Group.ID + "/deliveries", `{"action":"create_pull_request"}`},
		{http.MethodPost, "/acp/v1/delivery-groups/" + group.Group.ID + "/reconcile", `{}`},
		{http.MethodGet, "/acp/v1/delivery-groups/" + group.Group.ID + "/units/" + unitA.ID, ""},
		{http.MethodPost, "/acp/v1/delivery-groups/" + group.Group.ID + "/units/" + unitA.ID + "/prepare", `{"expected_version":1}`},
		{http.MethodPost, "/acp/v1/delivery-groups/" + group.Group.ID + "/units/" + unitA.ID + "/verify", `{"expected_version":1}`},
		{http.MethodPost, "/acp/v1/delivery-groups/" + group.Group.ID + "/units/" + unitA.ID + "/deliveries", `{"action":"create_pull_request","base_revision":"` + unitA.BaseRevision + `","assembled_revision":"` + unitA.AssembledRevision + `"}`},
		{http.MethodGet, "/acp/v1/delivery-groups/" + group.Group.ID + "/units/" + unitA.ID + "/deliveries/" + fakeDelID, ""},
		{http.MethodPost, "/acp/v1/delivery-groups/" + group.Group.ID + "/units/" + unitA.ID + "/deliveries/" + fakeDelID + "/resolve", `{"expected_version":1,"resolution":"confirm_not_applied","reason":"test"}`},
	}
	for _, ep := range endpoints {
		key := ""
		if ep.method != http.MethodGet {
			key = uuid.NewV4().String()
		}
		doAPIRequestWithAuth(t, env.handler, ep.method, ep.path, ep.body, key, coordCred.Token, coordCred.Participant, 401)
		doAPIRequestWithAuth(t, env.handler, ep.method, ep.path, ep.body, key, devCred.Token, devCred.Participant, 401)
		if strings.HasPrefix(ep.path, "/acp/v1/") {
			doAPIRequestWithAuth(t, env.handler, ep.method, ep.path, ep.body, key, deliveryTestOwnerToken, "coordinator", 401)
		}
	}
}

func (e *apiDeliveryGroupEnv) mustDecode(raw []byte, dst any) {
	e.t.Helper()
	if err := json.Unmarshal(raw, dst); err != nil {
		e.t.Fatal(err)
	}
}

func (e *apiDeliveryGroupEnv) advanceMain(fileName, content string) string {
	e.t.Helper()
	if err := os.WriteFile(filepath.Join(e.repo, fileName), []byte(content), 0o600); err != nil {
		e.t.Fatal(err)
	}
	runAPIGit(e.t, e.repo, "add", fileName)
	runAPIGit(e.t, e.repo, "commit", "-m", "advance main "+fileName)
	return e.mainHead()
}

func (e *apiDeliveryGroupEnv) createResolvedConflictCommit(revA, revB, fileName, content string) string {
	e.t.Helper()
	resolveDir := filepath.Join(e.t.TempDir(), "resolve")
	runAPIGit(e.t, e.repo, "worktree", "add", "--detach", resolveDir, revA)
	e.t.Cleanup(func() { _ = os.RemoveAll(resolveDir) })
	runAPIGit(e.t, resolveDir, "merge", "--no-commit", "-s", "ours", revB)
	if err := os.WriteFile(filepath.Join(resolveDir, fileName), []byte(content), 0o600); err != nil {
		e.t.Fatal(err)
	}
	runAPIGit(e.t, resolveDir, "add", fileName)
	runAPIGit(e.t, resolveDir, "commit", "-m", "resolve "+fileName)
	return runAPIGit(e.t, resolveDir, "rev-parse", "HEAD")
}

// Observable failure: After main advances or delivery_branch is tampered, GET
// delivery-group or unit falsely reports readiness=ready and verified=true on
// the old base instead of reflecting live Git drift via InspectGroupGit.
func TestDeliveryGroupsLiveGitDriftAndTamperDowngradeShowAndUnit(t *testing.T) {
	env := newAPIDeliveryGroupEnv(t, false, true)
	reqA, _ := env.createAcceptedRequest("Feature A", "a.txt", "alpha\n")
	reqB, _ := env.createAcceptedRequest("Feature B", "b.txt", "beta\n")

	var group domain.DeliveryGroupDetail
	env.mustDecode(env.ownerDo(http.MethodPost, "/acp/v1/projects/"+env.projectID+"/delivery-groups",
		`{"selection_kind":"request_list","requested_mode":"separate_prs","members":[{"request_id":"`+reqA+`"},{"request_id":"`+reqB+`","depends_on":["`+reqA+`"]}]}`,
		uuid.NewV4().String(), 200), &group)
	env.ownerDo(http.MethodPost, "/acp/v1/delivery-groups/"+group.Group.ID+"/prepare", `{}`, uuid.NewV4().String(), 200)

	env.mustDecode(env.ownerDo(http.MethodGet, "/acp/v1/delivery-groups/"+group.Group.ID, "", "", 200), &group)
	if group.Status != domain.DeliveryGroupStatusReady || group.Git == nil || !group.Git.Healthy {
		t.Fatalf("expected healthy ready group before drift, got status=%s git=%+v", group.Status, group.Git)
	}
	unitA := group.Units[0].Unit

	newMain := env.advanceMain("upstream.txt", "new main\n")
	assertGroupBaseDriftedOverHTTP(t, env, group.Group.ID, unitA.ID, newMain)

	runAPIGit(t, env.repo, "update-ref", "refs/heads/"+unitA.DeliveryBranch, newMain)
	assertGroupBranchTamperedOverHTTP(t, env, group.Group.ID)
}

func assertGroupBaseDriftedOverHTTP(t *testing.T, env *apiDeliveryGroupEnv, groupID, unitAID, newMain string) {
	t.Helper()
	var drifted domain.DeliveryGroupDetail
	env.mustDecode(env.ownerDo(http.MethodGet, "/acp/v1/delivery-groups/"+groupID, "", "", 200), &drifted)
	if drifted.Status == domain.DeliveryGroupStatusReady || drifted.Git == nil || drifted.Git.LiveTargetHead != newMain {
		t.Fatalf("group must reflect base drift to %s and not be ready: %+v", newMain, drifted)
	}
	u0 := drifted.Units[0]
	if u0.ReadinessState != domain.DeliveryUnitReadinessBaseDrifted || u0.Verification.Satisfied ||
		u0.Verification.State != domain.DeliveryUnitVerificationStale || u0.Git == nil || !u0.Git.BaseDrifted {
		t.Fatalf("unit A must reflect base drift: %+v", u0)
	}
	if drifted.Units[1].ReadinessState != domain.DeliveryUnitReadinessWaitingDependency {
		t.Fatalf("dependent unit B must reflect waiting_dependency after unit A drifted, got %s", drifted.Units[1].ReadinessState)
	}

	var unitADetail domain.DeliveryUnitDetail
	env.mustDecode(env.ownerDo(http.MethodGet, "/acp/v1/delivery-groups/"+groupID+"/units/"+unitAID, "", "", 200), &unitADetail)
	if unitADetail.ReadinessState != domain.DeliveryUnitReadinessBaseDrifted || unitADetail.Verification.Satisfied {
		t.Fatalf("single unit view must reflect base drift: %+v", unitADetail)
	}

	var gitInsp app.DeliveryGroupGitInspection
	env.mustDecode(env.ownerDo(http.MethodGet, "/acp/v1/delivery-groups/"+groupID+"/git", "", "", 200), &gitInsp)
	if gitInsp.LiveTargetHead != newMain || !gitInsp.Units[0].BaseDrifted || !gitInsp.Units[0].NeedsReassembly {
		t.Fatalf("unexpected /git inspection: %+v", gitInsp)
	}
}

func assertGroupBranchTamperedOverHTTP(t *testing.T, env *apiDeliveryGroupEnv, groupID string) {
	t.Helper()
	var tampered domain.DeliveryGroupDetail
	env.mustDecode(env.ownerDo(http.MethodGet, "/acp/v1/delivery-groups/"+groupID, "", "", 200), &tampered)
	if tampered.Status != domain.DeliveryGroupStatusBlocked ||
		tampered.Units[0].ReadinessState != domain.DeliveryUnitReadinessGitDrift ||
		tampered.Units[0].Git.DeliveryBranchMatches ||
		tampered.Units[1].ReadinessState != domain.DeliveryUnitReadinessBlockedDependency {
		t.Fatalf("expected git_drift + blocked_dependency after branch tamper, got status=%s A=%s B=%s",
			tampered.Status, tampered.Units[0].ReadinessState, tampered.Units[1].ReadinessState)
	}
}

// Observable failure: End-to-end Epic 8a acceptance scenarios break across HTTP,
// OpenAPI, SQLite, isolated Git, permissions, conflict resolution, and restart
// recovery (test-only recipient, never used in production arteld).
func TestDeliveryGroupsE2EAcceptanceOverHTTP(t *testing.T) {
	t.Run("combined_and_separate_prs_with_permission_gate", testCombinedAndSeparatePRsOverHTTP)
	t.Run("conflict_resolution_and_lost_response_restart_recovery_without_duplicate", testConflictAndLostResponseRecoveryOverHTTP)
}

func testCombinedAndSeparatePRsOverHTTP(t *testing.T) {
	env := newAPIDeliveryGroupEnv(t, true, true)
	baseMain := env.mainHead()
	reqA, revA := env.createAcceptedRequest("Feature A", "a.txt", "alpha\n")
	reqB, revB := env.createAcceptedRequest("Feature B", "b.txt", "beta\n")

	verifyCombinedPRAndPermissionGateOverHTTP(t, env, reqA, reqB)
	verifySeparatePRsAndListOverHTTP(t, env, reqA, reqB, revA, revB, baseMain)
}

func verifyCombinedPRAndPermissionGateOverHTTP(t *testing.T, env *apiDeliveryGroupEnv, reqA, reqB string) {
	t.Helper()
	var single domain.DeliveryGroupDetail
	env.mustDecode(env.ownerDo(http.MethodPost, "/acp/v1/projects/"+env.projectID+"/delivery-groups",
		`{"selection_kind":"goal","goal":"Combined A+B","requested_mode":"single_pr","members":[{"request_id":"`+reqA+`"},{"request_id":"`+reqB+`"}]}`,
		uuid.NewV4().String(), 200), &single)
	var prep app.PrepareDeliveryGroupReport
	env.mustDecode(env.ownerDo(http.MethodPost, "/acp/v1/delivery-groups/"+single.Group.ID+"/prepare", `{}`, uuid.NewV4().String(), 200), &prep)
	u := prep.Group.Units[0]
	if u.Verification.Satisfied || u.ReadinessState != domain.DeliveryUnitReadinessAwaitingVerification {
		t.Fatalf("combined revision must require fresh verification, got %+v", u.Verification)
	}
	env.mustDecode(env.ownerDo(http.MethodPost, "/acp/v1/delivery-groups/"+single.Group.ID+"/units/"+u.Unit.ID+"/verify",
		`{"expected_version":`+jsonNumber(u.Unit.Version)+`}`, uuid.NewV4().String(), 200), &u)
	if !u.Verification.Satisfied || u.ReadinessState != domain.DeliveryUnitReadinessReady {
		t.Fatalf("expected verified ready unit, got %+v", u)
	}

	env.ownerDo(http.MethodPost, "/acp/v1/delivery-groups/"+single.Group.ID+"/deliveries",
		`{"action":"create_pull_request"}`, uuid.NewV4().String(), 403)
	env.enablePRPermissions(0)
	env.ownerDo(http.MethodPut, "/acp/v1/requests/"+reqB+"/delivery-policy",
		`{"expected_version":0,"create_pull_request":false}`, uuid.NewV4().String(), 200)
	env.ownerDo(http.MethodPost, "/acp/v1/delivery-groups/"+single.Group.ID+"/deliveries",
		`{"action":"create_pull_request"}`, uuid.NewV4().String(), 403)
	if env.recipient.totalCalls() != 0 {
		t.Fatalf("expected 0 recipient calls while forbidden, got %d", env.recipient.totalCalls())
	}

	env.ownerDo(http.MethodPut, "/acp/v1/requests/"+reqB+"/delivery-policy",
		`{"expected_version":1,"create_pull_request":true}`, uuid.NewV4().String(), 200)
	var delReport app.DeliverDeliveryGroupReport
	env.mustDecode(env.ownerDo(http.MethodPost, "/acp/v1/delivery-groups/"+single.Group.ID+"/deliveries",
		`{"action":"create_pull_request"}`, uuid.NewV4().String(), 200), &delReport)
	if delReport.Group.Status != domain.DeliveryGroupStatusCompleted || len(delReport.Group.Units[0].Links) != 1 || env.recipient.totalCalls() != 1 {
		t.Fatalf("unexpected combined delivery report: status=%s links=%+v calls=%d", delReport.Group.Status, delReport.Group.Units[0].Links, env.recipient.totalCalls())
	}
}

func verifySeparatePRsAndListOverHTTP(t *testing.T, env *apiDeliveryGroupEnv, reqA, reqB, revA, revB, baseMain string) {
	t.Helper()
	var sep domain.DeliveryGroupDetail
	env.mustDecode(env.ownerDo(http.MethodPost, "/acp/v1/projects/"+env.projectID+"/delivery-groups",
		`{"selection_kind":"request_list","requested_mode":"separate_prs","members":[{"request_id":"`+reqA+`"},{"request_id":"`+reqB+`"}]}`,
		uuid.NewV4().String(), 200), &sep)
	env.ownerDo(http.MethodPost, "/acp/v1/delivery-groups/"+sep.Group.ID+"/prepare", `{}`, uuid.NewV4().String(), 200)
	var sepDel app.DeliverDeliveryGroupReport
	env.mustDecode(env.ownerDo(http.MethodPost, "/acp/v1/delivery-groups/"+sep.Group.ID+"/deliveries",
		`{"action":"create_pull_request"}`, uuid.NewV4().String(), 200), &sepDel)
	if sepDel.Group.Status != domain.DeliveryGroupStatusCompleted || len(sepDel.Group.Units[0].Links) != 1 || len(sepDel.Group.Units[1].Links) != 1 {
		t.Fatalf("expected 2 confirmed separate PR links, got %+v", sepDel.Group)
	}
	if sepDel.Group.Units[0].Unit.AssembledRevision != revA || sepDel.Group.Units[1].Unit.AssembledRevision != revB {
		t.Fatalf("expected direct verified SHAs A=%s B=%s", revA, revB)
	}
	if env.mainHead() != baseMain {
		t.Fatalf("target branch main was modified: %s -> %s", baseMain, env.mainHead())
	}
	var page store.DeliveryGroupPage
	env.mustDecode(env.ownerDo(http.MethodGet, "/acp/v1/projects/"+env.projectID+"/delivery-groups?limit=10", "", "", 200), &page)
	if len(page.Groups) != 2 {
		t.Fatalf("expected 2 groups in list, got %d", len(page.Groups))
	}
}

func testConflictAndLostResponseRecoveryOverHTTP(t *testing.T) {
	env := newAPIDeliveryGroupEnv(t, true, true)
	env.enablePRPermissions(0)
	baseMain := env.mainHead()
	reqA, revA := env.createAcceptedRequest("Edit shared A", "shared.txt", "from A\n")
	reqB, revB := env.createAcceptedRequest("Edit shared B", "shared.txt", "from B\n")

	verifyConflictResolutionOverHTTP(t, env, reqA, reqB, revA, revB)
	verifyLostResponseRestartRecoveryOverHTTP(t, env, reqA, reqB, baseMain)
}

func verifyConflictResolutionOverHTTP(t *testing.T, env *apiDeliveryGroupEnv, reqA, reqB, revA, revB string) {
	t.Helper()
	var confGroup domain.DeliveryGroupDetail
	env.mustDecode(env.ownerDo(http.MethodPost, "/acp/v1/projects/"+env.projectID+"/delivery-groups",
		`{"selection_kind":"goal","goal":"Conflicting combined","requested_mode":"single_pr","members":[{"request_id":"`+reqA+`"},{"request_id":"`+reqB+`"}]}`,
		uuid.NewV4().String(), 200), &confGroup)
	var prep app.PrepareDeliveryGroupReport
	env.mustDecode(env.ownerDo(http.MethodPost, "/acp/v1/delivery-groups/"+confGroup.Group.ID+"/prepare", `{}`, uuid.NewV4().String(), 200), &prep)
	if prep.Group.Status != domain.DeliveryGroupStatusBlocked || prep.Units[0].Outcome != "conflict" {
		t.Fatalf("expected conflict outcome, got status=%s unit=%+v", prep.Group.Status, prep.Units[0])
	}
	resolvedSHA := env.createResolvedConflictCommit(revA, revB, "shared.txt", "from A and B\n")
	u := prep.Group.Units[0].Unit
	var resUnit domain.DeliveryUnitDetail
	env.mustDecode(env.ownerDo(http.MethodPost, "/acp/v1/delivery-groups/"+confGroup.Group.ID+"/units/"+u.ID+"/prepare",
		`{"expected_version":`+jsonNumber(u.Version)+`,"resolved_revision":"`+resolvedSHA+`"}`, uuid.NewV4().String(), 200), &resUnit)
	if resUnit.Verification.Satisfied || resUnit.ReadinessState != domain.DeliveryUnitReadinessAwaitingVerification {
		t.Fatalf("conflict-resolved unit must await fresh verification, got %+v", resUnit.Verification)
	}
	env.ownerDo(http.MethodPost, "/acp/v1/delivery-groups/"+confGroup.Group.ID+"/units/"+u.ID+"/verify",
		`{"expected_version":`+jsonNumber(resUnit.Unit.Version)+`}`, uuid.NewV4().String(), 200)
	env.ownerDo(http.MethodPost, "/acp/v1/delivery-groups/"+confGroup.Group.ID+"/deliveries",
		`{"action":"create_pull_request"}`, uuid.NewV4().String(), 200)
}

func verifyLostResponseRestartRecoveryOverHTTP(t *testing.T, env *apiDeliveryGroupEnv, reqA, reqB, baseMain string) {
	t.Helper()
	var sep domain.DeliveryGroupDetail
	env.mustDecode(env.ownerDo(http.MethodPost, "/acp/v1/projects/"+env.projectID+"/delivery-groups",
		`{"selection_kind":"request_list","requested_mode":"separate_prs","members":[{"request_id":"`+reqA+`"},{"request_id":"`+reqB+`"}]}`,
		uuid.NewV4().String(), 200), &sep)
	env.ownerDo(http.MethodPost, "/acp/v1/delivery-groups/"+sep.Group.ID+"/prepare", `{}`, uuid.NewV4().String(), 200)

	env.recipient.mu.Lock()
	env.recipient.failOn["pr-1:create_pull_request"] = context.DeadlineExceeded
	env.recipient.mu.Unlock()

	var firstDel app.DeliverDeliveryGroupReport
	env.mustDecode(env.ownerDo(http.MethodPost, "/acp/v1/delivery-groups/"+sep.Group.ID+"/deliveries",
		`{"action":"create_pull_request"}`, uuid.NewV4().String(), 200), &firstDel)
	if firstDel.Group.Status != domain.DeliveryGroupStatusUnknown || len(firstDel.Units) != 1 || firstDel.Units[0].Outcome != "unknown" {
		t.Fatalf("expected unknown outcome on pr-1 response loss, got %+v", firstDel)
	}
	if err := env.store.RecoverACP(t.Context()); err != nil {
		t.Fatal(err)
	}
	var delDetail store.DeliveryUnitDeliveryDetail
	env.mustDecode(env.ownerDo(http.MethodGet, "/acp/v1/delivery-groups/"+sep.Group.ID+"/units/"+firstDel.Units[0].UnitID+"/deliveries/"+firstDel.Units[0].Delivery.ID, "", "", 200), &delDetail)
	if delDetail.Delivery.State != domain.RevisionDeliveryStateUnknown || delDetail.Recovery == nil {
		t.Fatalf("expected unknown delivery with recovery guide, got %+v", delDetail)
	}

	callsBeforeRetry := env.recipient.countForUnit("pr-1")
	env.ownerDo(http.MethodPost, "/acp/v1/delivery-groups/"+sep.Group.ID+"/deliveries",
		`{"action":"create_pull_request"}`, uuid.NewV4().String(), 409)
	if env.recipient.countForUnit("pr-1") != callsBeforeRetry {
		t.Fatalf("blind retry invoked pr-1 again")
	}

	var rec app.ReconcileDeliveryGroupReport
	env.mustDecode(env.ownerDo(http.MethodPost, "/acp/v1/delivery-groups/"+sep.Group.ID+"/reconcile", `{}`, uuid.NewV4().String(), 200), &rec)
	if len(rec.Reconciled) != 1 || rec.Reconciled[0].Status != domain.RevisionDeliveryStateSucceeded {
		t.Fatalf("expected reconciled pr-1 succeeded, got %+v", rec)
	}

	var resumed app.DeliverDeliveryGroupReport
	env.mustDecode(env.ownerDo(http.MethodPost, "/acp/v1/delivery-groups/"+sep.Group.ID+"/deliveries",
		`{"action":"create_pull_request"}`, uuid.NewV4().String(), 200), &resumed)
	if resumed.Group.Status != domain.DeliveryGroupStatusCompleted ||
		resumed.Units[0].Outcome != "already_succeeded" || resumed.Units[1].Outcome != "succeeded" {
		t.Fatalf("expected pr-1 skipped and pr-2 succeeded, got %+v", resumed.Units)
	}
	if env.recipient.countForUnit("pr-1") != callsBeforeRetry || env.recipient.countForUnit("pr-2") != 1 {
		t.Fatalf("unexpected recipient call counts: pr-1=%d pr-2=%d", env.recipient.countForUnit("pr-1"), env.recipient.countForUnit("pr-2"))
	}
	if env.mainHead() != baseMain {
		t.Fatalf("main branch was modified: %s -> %s", baseMain, env.mainHead())
	}
	var refs []string
	for _, u := range resumed.Group.Units {
		for _, l := range u.Links {
			refs = append(refs, l.ExternalRef)
		}
	}
	if len(refs) != 2 || slices.Contains(refs, "") {
		t.Fatalf("expected 2 real confirmed links, got %+v", refs)
	}
}
