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
	h := protectWorkFixture(t, s, deliveryTestOwnerToken, "127.0.0.1:7331", New(t.Context(), s, opts...))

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

func (e *apiDeliveryGroupEnv) createAcceptedRequestWithGoalID(goal, goalID, fileName, content string) (reqID, rev string) {
	e.t.Helper()
	payload := map[string]any{"project_id": e.projectID, "goal": goal}
	if goalID != "" {
		payload["delivery_goal_id"] = goalID
	}
	rawPayload, _ := json.Marshal(payload)
	createBody := e.ownerDo(http.MethodPost, "/acp/v1/requests", string(rawPayload), uuid.NewV4().String(), 200)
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
		`{"state":"review","review_action":"accept","expected_version":3,"reason":"accepted"}`, uuid.NewV4().String(), coordCred.Token, coordCred.Participant, 200)
	doAPIRequestWithAuth(e.t, e.handler, http.MethodPost, "/acp/v1/requests/"+req.ID+"/close",
		`{"revision":"`+rev+`","verification":"local tests passed","summary":"Completed `+fileName+`"}`,
		uuid.NewV4().String(), coordCred.Token, coordCred.Participant, 200)
	return req.ID, rev
}

func (e *apiDeliveryGroupEnv) createAcceptedRequest(goal, fileName, content string) (reqID, rev string) {
	return e.createAcceptedRequestWithGoalID(goal, "", fileName, content)
}

// runIsolatedTestGroupingAgent simulates an isolated decision agent that sees
// ONLY the credential-free DeliveryGroupDecisionPacket JSON (zero tokens, zero
// grants, zero store/API access) and emits a structured response JSON.
func runIsolatedTestGroupingAgent(packetJSON []byte, label string) []byte {
	var packet domain.DeliveryGroupDecisionPacket
	if err := json.Unmarshal(packetJSON, &packet); err != nil {
		panic(err)
	}
	strategy := domain.DeliveryGroupingStrategySeparatePRs
	explanation := "Members modify disjoint files and can be verified and rolled back independently."
	if len(packet.OverlappingFiles) > 0 && slices.Contains(packet.GroupingPolicy.AllowedModes, domain.DeliveryGroupingModeSinglePR) {
		strategy = domain.DeliveryGroupingStrategySinglePR
		explanation = "Members touch overlapping file " + packet.OverlappingFiles[0].Path + "; combine into one PR for joint verification."
	}
	resp := domain.DeliveryGroupDecisionResponse{
		SchemaVersion:         domain.DeliveryGroupDecisionResponseSchema,
		GroupID:               packet.GroupID,
		GroupVersion:          packet.GroupVersion,
		GroupingPolicyVersion: packet.GroupingPolicy.Version,
		PacketDigest:          packet.PacketDigest,
		AgentLabel:            label,
		Strategy:              strategy,
		Explanation:           explanation,
	}
	out, _ := json.Marshal(resp)
	return out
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

	// Manual /decision forbids forged decided_by=agent, agent_label on owner decision, and empty explanation.
	env.ownerDo(http.MethodPost, "/acp/v1/delivery-groups/"+group.Group.ID+"/decision",
		`{"expected_version":1,"decided_by":"agent","strategy":"separate_prs","explanation":"forged"}`,
		uuid.NewV4().String(), 400)
	env.ownerDo(http.MethodPost, "/acp/v1/delivery-groups/"+group.Group.ID+"/decision",
		`{"expected_version":1,"decided_by":"owner","agent_label":"coordinator","strategy":"separate_prs","explanation":"disallowed field"}`,
		uuid.NewV4().String(), 400)
	env.ownerDo(http.MethodPost, "/acp/v1/delivery-groups/"+group.Group.ID+"/decision",
		`{"expected_version":1,"decided_by":"owner","strategy":"separate_prs","explanation":"   "}`,
		uuid.NewV4().String(), 400)
	env.ownerDo(http.MethodPost, "/acp/v1/delivery-groups/"+group.Group.ID+"/decision",
		`{"expected_version":1,"decided_by":"owner","strategy":"single_pr","explanation":"Trying to bypass project rules"}`,
		uuid.NewV4().String(), 409)

	// Export credential-free decision packet and import structured decision from isolated test agent.
	packetRaw := env.ownerDo(http.MethodGet, "/acp/v1/delivery-groups/"+group.Group.ID+"/decision-packet", "", "", 200)
	if strings.Contains(string(packetRaw), deliveryTestOwnerToken) || strings.Contains(string(packetRaw), coordCred.Token) {
		t.Fatal("decision packet leaked credentials")
	}
	agentResp := runIsolatedTestGroupingAgent(packetRaw, "isolated-grouping-agent")
	decRaw := env.ownerDo(http.MethodPost, "/acp/v1/delivery-groups/"+group.Group.ID+"/decision/import",
		string(agentResp), uuid.NewV4().String(), 200)
	if err := json.Unmarshal(decRaw, &group); err != nil {
		t.Fatal(err)
	}
	if len(group.Units) != 2 || group.Group.DecisionSource != domain.DeliveryDecisionSourceAgent || group.Group.DecisionAgentLabel != "isolated-grouping-agent" {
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

	// Default production daemon:
	// - verify without check runner -> 409 conflict (unit stays awaiting_verification);
	// - deliver when default Epic 8 permissions are false -> 403 forbidden;
	// - deliver after enabling Epic 8 permissions when target == nil -> 409 conflict;
	// - reconcile without inspector -> 409 conflict; links remain empty.
	env.ownerDo(http.MethodPost, "/acp/v1/delivery-groups/"+group.Group.ID+"/units/"+unitA.ID+"/verify",
		`{"expected_version":`+jsonNumber(unitA.Version)+`}`, uuid.NewV4().String(), 409)
	env.ownerDo(http.MethodPost, "/acp/v1/delivery-groups/"+group.Group.ID+"/deliveries",
		`{"action":"create_pull_request"}`, uuid.NewV4().String(), 403)
	env.ownerDo(http.MethodPost, "/acp/v1/delivery-groups/"+group.Group.ID+"/units/"+unitA.ID+"/deliveries",
		`{"action":"create_pull_request","base_revision":"`+unitA.BaseRevision+`","assembled_revision":"`+unitA.AssembledRevision+`"}`,
		uuid.NewV4().String(), 403)
	env.enablePRPermissions(0)
	env.ownerDo(http.MethodPost, "/acp/v1/delivery-groups/"+group.Group.ID+"/deliveries",
		`{"action":"create_pull_request"}`, uuid.NewV4().String(), 409)
	env.ownerDo(http.MethodPost, "/acp/v1/delivery-groups/"+group.Group.ID+"/units/"+unitA.ID+"/deliveries",
		`{"action":"create_pull_request","base_revision":"`+unitA.BaseRevision+`","assembled_revision":"`+unitA.AssembledRevision+`"}`,
		uuid.NewV4().String(), 409)
	env.ownerDo(http.MethodPost, "/acp/v1/delivery-groups/"+group.Group.ID+"/reconcile",
		`{}`, uuid.NewV4().String(), 409)

	// Re-check show: still zero links (never fabricated).
	showRaw := env.ownerDo(http.MethodGet, "/acp/v1/delivery-groups/"+group.Group.ID, "", "", 200)
	var liveGroup domain.DeliveryGroupDetail
	if err := json.Unmarshal(showRaw, &liveGroup); err != nil {
		t.Fatal(err)
	}
	if len(liveGroup.Units[0].Links) != 0 {
		t.Fatalf("expected zero links in local-only mode, got %+v", liveGroup.Units[0].Links)
	}

	// Single-request grants (coordinator, developer) and owner+participant MUST be rejected with 401 on ALL 18 endpoints.
	assertAllDeliveryGroupEndpointsRejectGrants(t, env, group.Group.ID, unitA, reqA, agentResp, coordCred, devCred)
}

func assertAllDeliveryGroupEndpointsRejectGrants(
	t *testing.T,
	env *apiDeliveryGroupEnv,
	groupID string,
	unitA domain.DeliveryUnit,
	reqA string,
	agentResp []byte,
	coordCred, devCred app.RequestCredential,
) {
	t.Helper()
	fakeDelID := uuid.NewV4().String()
	endpoints := []struct{ method, path, body string }{
		{http.MethodGet, "/v1/projects/" + env.projectID + "/delivery-grouping-policy", ""},
		{http.MethodPut, "/v1/projects/" + env.projectID + "/delivery-grouping-policy", `{"expected_version":1,"default_mode":"auto","allowed_modes":["auto"]}`},
		{http.MethodGet, "/acp/v1/projects/" + env.projectID + "/delivery-groups", ""},
		{http.MethodPost, "/acp/v1/projects/" + env.projectID + "/delivery-groups", `{"selection_kind":"request_list","members":[{"request_id":"` + reqA + `"}]}`},
		{http.MethodGet, "/acp/v1/delivery-groups/" + groupID, ""},
		{http.MethodGet, "/acp/v1/delivery-groups/" + groupID + "/git", ""},
		{http.MethodGet, "/acp/v1/delivery-groups/" + groupID + "/decision-packet", ""},
		{http.MethodPost, "/acp/v1/delivery-groups/" + groupID + "/decision", `{"expected_version":2,"decided_by":"owner","strategy":"separate_prs","explanation":"no"}`},
		{http.MethodPost, "/acp/v1/delivery-groups/" + groupID + "/decision/import", string(agentResp)},
		{http.MethodPost, "/acp/v1/delivery-groups/" + groupID + "/prepare", `{}`},
		{http.MethodPost, "/acp/v1/delivery-groups/" + groupID + "/deliveries", `{"action":"create_pull_request"}`},
		{http.MethodPost, "/acp/v1/delivery-groups/" + groupID + "/reconcile", `{}`},
		{http.MethodGet, "/acp/v1/delivery-groups/" + groupID + "/units/" + unitA.ID, ""},
		{http.MethodPost, "/acp/v1/delivery-groups/" + groupID + "/units/" + unitA.ID + "/prepare", `{"expected_version":1}`},
		{http.MethodPost, "/acp/v1/delivery-groups/" + groupID + "/units/" + unitA.ID + "/verify", `{"expected_version":1}`},
		{http.MethodPost, "/acp/v1/delivery-groups/" + groupID + "/units/" + unitA.ID + "/deliveries", `{"action":"create_pull_request","base_revision":"` + unitA.BaseRevision + `","assembled_revision":"` + unitA.AssembledRevision + `"}`},
		{http.MethodGet, "/acp/v1/delivery-groups/" + groupID + "/units/" + unitA.ID + "/deliveries/" + fakeDelID, ""},
		{http.MethodPost, "/acp/v1/delivery-groups/" + groupID + "/units/" + unitA.ID + "/deliveries/" + fakeDelID + "/resolve", `{"expected_version":1,"resolution":"confirm_not_applied","reason":"test"}`},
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

// Observable failure: Selecting a group by shared goal_id still requires
// listing member UUIDs, leaks requests from another project with the same
// goal_id, or mutates membership when later requests share the goal_id.
func TestDeliveryGroupsGoalIDSelectionProjectBoundaryAndSnapshotImmutability(t *testing.T) {
	env := newAPIDeliveryGroupEnv(t, false, false)
	goalID := "goal-epic8a-ab"
	reqA, _ := env.createAcceptedRequestWithGoalID("Task A", goalID, "a.txt", "alpha\n")
	reqB, _ := env.createAcceptedRequestWithGoalID("Task B", goalID, "b.txt", "beta\n")
	// Concurrent unrelated request in same project (different/no goal_id) must NOT be guessed into the group.
	env.createAcceptedRequestWithGoalID("Concurrent unrelated", "other-goal", "c.txt", "gamma\n")

	// Request in a DIFFERENT project with the EXACT same goal_id must NEVER leak across project boundaries.
	otherRepo := initAPIGitRepo(t)
	var otherProj domain.Project
	env.mustDecode(env.ownerDo(http.MethodPost, "/v1/projects",
		`{"name":"OtherGoalProj","root_path":"`+otherRepo+`","review_mode":"coordinator"}`, uuid.NewV4().String(), 201), &otherProj)
	env.ownerDo(http.MethodPost, "/acp/v1/requests",
		`{"project_id":"`+otherProj.ID+`","goal":"Foreign task","delivery_goal_id":"`+goalID+`"}`, uuid.NewV4().String(), 200)

	// Invalid usages: goal_id with request_list -> 400; unknown goal_id -> 409.
	env.ownerDo(http.MethodPost, "/acp/v1/projects/"+env.projectID+"/delivery-groups",
		`{"selection_kind":"request_list","goal_id":"`+goalID+`"}`, uuid.NewV4().String(), 400)
	env.ownerDo(http.MethodPost, "/acp/v1/projects/"+env.projectID+"/delivery-groups",
		`{"selection_kind":"goal","goal_id":"missing-goal"}`, uuid.NewV4().String(), 409)

	// Create group purely by goal_id WITHOUT passing members.
	var grp domain.DeliveryGroupDetail
	env.mustDecode(env.ownerDo(http.MethodPost, "/acp/v1/projects/"+env.projectID+"/delivery-groups",
		`{"selection_kind":"goal","goal_id":"`+goalID+`","goal":"Ship A and B","requested_mode":"separate_prs"}`,
		uuid.NewV4().String(), 200), &grp)
	if grp.Group.GoalID != goalID || len(grp.Members) != 2 || grp.Members[0].RequestID != reqA || grp.Members[1].RequestID != reqB {
		t.Fatalf("expected frozen goal_id members [%s,%s], got %+v", reqA, reqB, grp.Members)
	}

	// Creating another request later with the same goal_id MUST NOT mutate the existing group's frozen composition.
	env.ownerDo(http.MethodPost, "/acp/v1/requests",
		`{"project_id":"`+env.projectID+`","goal":"Late arrival","delivery_goal_id":"`+goalID+`"}`, uuid.NewV4().String(), 200)
	var reloaded domain.DeliveryGroupDetail
	env.mustDecode(env.ownerDo(http.MethodGet, "/acp/v1/delivery-groups/"+grp.Group.ID, "", "", 200), &reloaded)
	if len(reloaded.Members) != 2 || reloaded.Members[0].RequestID != reqA || reloaded.Members[1].RequestID != reqB {
		t.Fatalf("group membership mutated after later request creation: %+v", reloaded.Members)
	}
}

// Observable failure: Stale/incomplete/disallowed agent decision responses are
// applied instead of staying in awaiting_decision, OR repeating decide after
// prepare (assembled or conflict) deletes assembly/verifications while leaving
// stale Git delivery branches behind.
func TestDeliveryGroupsAgentPacketValidationAndDecisionLockedAfterPrepare(t *testing.T) {
	env := newAPIDeliveryGroupEnv(t, true, true)
	env.enablePRPermissions(0)
	reqA, _ := env.createAcceptedRequestWithGoalID("Disjoint A", "auto-goal-1", "a.txt", "alpha\n")
	reqB, _ := env.createAcceptedRequestWithGoalID("Disjoint B", "auto-goal-1", "b.txt", "beta\n")

	var grp domain.DeliveryGroupDetail
	env.mustDecode(env.ownerDo(http.MethodPost, "/acp/v1/projects/"+env.projectID+"/delivery-groups",
		`{"selection_kind":"goal","goal_id":"auto-goal-1","requested_mode":"auto"}`, uuid.NewV4().String(), 200), &grp)
	packetV0Raw := env.ownerDo(http.MethodGet, "/acp/v1/delivery-groups/"+grp.Group.ID+"/decision-packet", "", "", 200)
	var packetV0 domain.DeliveryGroupDecisionPacket
	env.mustDecode(packetV0Raw, &packetV0)
	if len(packetV0.Members) != 2 || !slices.Equal(packetV0.Members[0].ChangedFiles, []string{"a.txt"}) || len(packetV0.OverlappingFiles) != 0 {
		t.Fatalf("unexpected decision packet evidence: %+v", packetV0)
	}

	// Narrow project grouping policy after exporting packetV0 -> old agent response becomes STALE (409) and group stays awaiting_decision.
	env.ownerDo(http.MethodPut, "/v1/projects/"+env.projectID+"/delivery-grouping-policy",
		`{"expected_version":0,"default_mode":"auto","allowed_modes":["auto","separate_prs"]}`, uuid.NewV4().String(), 200)
	staleResp := runIsolatedTestGroupingAgent(packetV0Raw, "test-agent")
	env.ownerDo(http.MethodPost, "/acp/v1/delivery-groups/"+grp.Group.ID+"/decision/import", string(staleResp), uuid.NewV4().String(), 409)

	// Export fresh packet (policy v1), verify disallowed strategy (409) and incomplete explanation (400) keep group awaiting_decision.
	packetV1Raw := env.ownerDo(http.MethodGet, "/acp/v1/delivery-groups/"+grp.Group.ID+"/decision-packet", "", "", 200)
	var packetV1 domain.DeliveryGroupDecisionPacket
	env.mustDecode(packetV1Raw, &packetV1)
	disallowed, _ := json.Marshal(domain.DeliveryGroupDecisionResponse{
		SchemaVersion: domain.DeliveryGroupDecisionResponseSchema, GroupID: grp.Group.ID,
		GroupVersion: packetV1.GroupVersion, GroupingPolicyVersion: packetV1.GroupingPolicy.Version,
		PacketDigest: packetV1.PacketDigest, AgentLabel: "test-agent",
		Strategy: domain.DeliveryGroupingStrategySinglePR, Explanation: "disallowed by project policy",
	})
	env.ownerDo(http.MethodPost, "/acp/v1/delivery-groups/"+grp.Group.ID+"/decision/import", string(disallowed), uuid.NewV4().String(), 409)
	incomplete, _ := json.Marshal(domain.DeliveryGroupDecisionResponse{
		SchemaVersion: domain.DeliveryGroupDecisionResponseSchema, GroupID: grp.Group.ID,
		GroupVersion: packetV1.GroupVersion, GroupingPolicyVersion: packetV1.GroupingPolicy.Version,
		PacketDigest: packetV1.PacketDigest, AgentLabel: "test-agent",
		Strategy: domain.DeliveryGroupingStrategySeparatePRs, Explanation: "   ",
	})
	env.ownerDo(http.MethodPost, "/acp/v1/delivery-groups/"+grp.Group.ID+"/decision/import", string(incomplete), uuid.NewV4().String(), 400)

	var stillWaiting domain.DeliveryGroupDetail
	env.mustDecode(env.ownerDo(http.MethodGet, "/acp/v1/delivery-groups/"+grp.Group.ID, "", "", 200), &stillWaiting)
	if stillWaiting.Status != domain.DeliveryGroupStatusAwaitingDecision {
		t.Fatalf("expected group to stay awaiting_decision after rejected responses, got %s", stillWaiting.Status)
	}

	// Valid isolated agent decision imports cleanly and supports exact idempotent retry,
	// while reusing the same Idempotency-Key with a DIFFERENT valid packet_digest MUST return 409.
	validResp := runIsolatedTestGroupingAgent(packetV1Raw, "test-agent")
	importKey := uuid.NewV4().String()
	env.mustDecode(env.ownerDo(http.MethodPost, "/acp/v1/delivery-groups/"+grp.Group.ID+"/decision/import", string(validResp), importKey, 200), &grp)
	env.ownerDo(http.MethodPost, "/acp/v1/delivery-groups/"+grp.Group.ID+"/decision/import", string(validResp), importKey, 200)
	var diffDigestResp domain.DeliveryGroupDecisionResponse
	env.mustDecode(validResp, &diffDigestResp)
	diffDigestResp.PacketDigest = strings.Repeat("a", 64)
	if diffDigestResp.PacketDigest == packetV1.PacketDigest {
		diffDigestResp.PacketDigest = strings.Repeat("b", 64)
	}
	diffDigestBody, _ := json.Marshal(diffDigestResp)
	env.ownerDo(http.MethodPost, "/acp/v1/delivery-groups/"+grp.Group.ID+"/decision/import", string(diffDigestBody), importKey, 409)
	if grp.Group.DecisionSource != domain.DeliveryDecisionSourceAgent || grp.Group.ResolvedStrategy != domain.DeliveryGroupingStrategySeparatePRs {
		t.Fatalf("unexpected imported decision: %+v", grp.Group)
	}

	// Prepare group -> then attempting to replace decision (or re-export packet) MUST be rejected with 409,
	// preserving units, branches, and allowing delivery to proceed cleanly.
	env.ownerDo(http.MethodPost, "/acp/v1/delivery-groups/"+grp.Group.ID+"/prepare", `{}`, uuid.NewV4().String(), 200)
	env.ownerDo(http.MethodGet, "/acp/v1/delivery-groups/"+grp.Group.ID+"/decision-packet", "", "", 409)
	env.ownerDo(http.MethodPost, "/acp/v1/delivery-groups/"+grp.Group.ID+"/decision",
		`{"expected_version":2,"decided_by":"owner","strategy":"separate_prs","explanation":"replace after prepare"}`,
		uuid.NewV4().String(), 409)
	var delReport app.DeliverDeliveryGroupReport
	env.mustDecode(env.ownerDo(http.MethodPost, "/acp/v1/delivery-groups/"+grp.Group.ID+"/deliveries",
		`{"action":"create_pull_request"}`, uuid.NewV4().String(), 200), &delReport)
	if delReport.Group.Status != domain.DeliveryGroupStatusCompleted {
		t.Fatalf("existing prepared group must remain deliverable after rejected re-decide, got %s", delReport.Group.Status)
	}

	// Also verify decision replacement is rejected after a CONFLICT assembly.
	env.ownerDo(http.MethodPut, "/v1/projects/"+env.projectID+"/delivery-grouping-policy",
		`{"expected_version":1,"default_mode":"auto","allowed_modes":["auto","single_pr","separate_prs"]}`, uuid.NewV4().String(), 200)
	reqC, _ := env.createAcceptedRequestWithGoalID("Conflict A", "auto-conflict", "shared.txt", "line A\n")
	reqD, _ := env.createAcceptedRequestWithGoalID("Conflict B", "auto-conflict", "shared.txt", "line B\n")
	var confGrp domain.DeliveryGroupDetail
	env.mustDecode(env.ownerDo(http.MethodPost, "/acp/v1/projects/"+env.projectID+"/delivery-groups",
		`{"selection_kind":"goal","goal_id":"auto-conflict","requested_mode":"auto"}`, uuid.NewV4().String(), 200), &confGrp)
	confPacketRaw := env.ownerDo(http.MethodGet, "/acp/v1/delivery-groups/"+confGrp.Group.ID+"/decision-packet", "", "", 200)
	confAgentResp := runIsolatedTestGroupingAgent(confPacketRaw, "overlap-agent")
	env.mustDecode(env.ownerDo(http.MethodPost, "/acp/v1/delivery-groups/"+confGrp.Group.ID+"/decision/import",
		string(confAgentResp), uuid.NewV4().String(), 200), &confGrp)
	if confGrp.Group.ResolvedStrategy != domain.DeliveryGroupingStrategySinglePR {
		t.Fatalf("expected isolated agent to pick single_pr on overlapping shared.txt, got %s", confGrp.Group.ResolvedStrategy)
	}
	env.ownerDo(http.MethodPost, "/acp/v1/delivery-groups/"+confGrp.Group.ID+"/prepare", `{}`, uuid.NewV4().String(), 200)
	env.ownerDo(http.MethodPost, "/acp/v1/delivery-groups/"+confGrp.Group.ID+"/decision",
		`{"expected_version":2,"decided_by":"owner","strategy":"separate_prs","explanation":"replace after conflict"}`,
		uuid.NewV4().String(), 409)
	_ = reqA
	_ = reqB
	_ = reqC
	_ = reqD
}

// Observable failure (adversarial-6): ImportAgentDecision writes an unverified
// response on a speculative future group_version N+1, or accepts a stale packet
// after target_branch advances without a version bump, after a member request
// closes/changes permissions, or after a concurrent decision commits.
func TestDeliveryGroupsImportAgentDecisionFreshnessAndConcurrentRaceGuards(t *testing.T) {
	env := newAPIDeliveryGroupEnv(t, false, false)
	reqA, _ := env.createAcceptedRequest("Ready A", "a.txt", "alpha\n")

	// Create open request B that we will later close after exporting a packet.
	var reqB domain.Request
	env.mustDecode(env.ownerDo(http.MethodPost, "/acp/v1/requests",
		`{"project_id":"`+env.projectID+`","goal":"Pending B"}`, uuid.NewV4().String(), 200), &reqB)
	coordB := env.issueCredential(reqB.ID, "coordinator")
	env.mustDecode(doAPIRequestWithAuth(t, env.handler, http.MethodPost, "/acp/v1/requests/"+reqB.ID+"/start",
		`{}`, uuid.NewV4().String(), coordB.Token, coordB.Participant, 200), &reqB)
	var cardB domain.RequestCard
	env.mustDecode(doAPIRequestWithAuth(t, env.handler, http.MethodPost, "/acp/v1/requests/"+reqB.ID+"/cards",
		`{"title":"Card B"}`, uuid.NewV4().String(), coordB.Token, coordB.Participant, 200), &cardB)
	devB := env.issueCredential(reqB.ID, cardB.ID)

	var grp domain.DeliveryGroupDetail
	env.mustDecode(env.ownerDo(http.MethodPost, "/acp/v1/projects/"+env.projectID+"/delivery-groups",
		`{"selection_kind":"request_list","requested_mode":"auto","members":[{"request_id":"`+reqA+`"},{"request_id":"`+reqB.ID+`"}]}`,
		uuid.NewV4().String(), 200), &grp)

	// 1. Speculative future version N+1 (group is at v1, response claims v2) MUST fail 409 without writing.
	futureBody, _ := json.Marshal(domain.DeliveryGroupDecisionResponse{
		SchemaVersion: domain.DeliveryGroupDecisionResponseSchema, GroupID: grp.Group.ID,
		GroupVersion: 2, GroupingPolicyVersion: 0, PacketDigest: strings.Repeat("f", 64),
		AgentLabel: "future-agent", Strategy: domain.DeliveryGroupingStrategySinglePR, Explanation: "speculative future",
	})
	env.ownerDo(http.MethodPost, "/acp/v1/delivery-groups/"+grp.Group.ID+"/decision/import", string(futureBody), uuid.NewV4().String(), 409)

	// 2. Target branch advances WITHOUT changing group or policy version -> exported packet becomes STALE (409).
	pkt1Raw := env.ownerDo(http.MethodGet, "/acp/v1/delivery-groups/"+grp.Group.ID+"/decision-packet", "", "", 200)
	resp1 := runIsolatedTestGroupingAgent(pkt1Raw, "agent-before-main")
	env.advanceMain("main-only.txt", "main moved\n")
	env.ownerDo(http.MethodPost, "/acp/v1/delivery-groups/"+grp.Group.ID+"/decision/import", string(resp1), uuid.NewV4().String(), 409)

	// 3. Open member B closes WITHOUT changing group version -> exported packet becomes STALE (409).
	pkt2Raw := env.ownerDo(http.MethodGet, "/acp/v1/delivery-groups/"+grp.Group.ID+"/decision-packet", "", "", 200)
	resp2 := runIsolatedTestGroupingAgent(pkt2Raw, "agent-before-close")
	closeOpenRequestForTest(t, env, reqB, cardB, coordB, devB, "b.txt", "beta\n")
	env.ownerDo(http.MethodPost, "/acp/v1/delivery-groups/"+grp.Group.ID+"/decision/import", string(resp2), uuid.NewV4().String(), 409)

	// 4. Effective Epic 8 permissions change WITHOUT changing group version -> exported packet becomes STALE (409).
	pkt3Raw := env.ownerDo(http.MethodGet, "/acp/v1/delivery-groups/"+grp.Group.ID+"/decision-packet", "", "", 200)
	resp3 := runIsolatedTestGroupingAgent(pkt3Raw, "agent-before-perm")
	env.enablePRPermissions(0)
	env.ownerDo(http.MethodPost, "/acp/v1/delivery-groups/"+grp.Group.ID+"/decision/import", string(resp3), uuid.NewV4().String(), 409)

	// 5. Concurrent decision: export fresh packet, owner commits v1->v2 first, stale agent response MUST NOT replace owner's decision.
	pkt4Raw := env.ownerDo(http.MethodGet, "/acp/v1/delivery-groups/"+grp.Group.ID+"/decision-packet", "", "", 200)
	resp4 := runIsolatedTestGroupingAgent(pkt4Raw, "losing-agent")
	env.ownerDo(http.MethodPost, "/acp/v1/delivery-groups/"+grp.Group.ID+"/decision",
		`{"expected_version":1,"decided_by":"owner","strategy":"single_pr","explanation":"owner decided first"}`,
		uuid.NewV4().String(), 200)
	env.ownerDo(http.MethodPost, "/acp/v1/delivery-groups/"+grp.Group.ID+"/decision/import", string(resp4), uuid.NewV4().String(), 409)
	// Also confirm speculative v2 future response STILL cannot overwrite v2 because digest doesn't match v2!
	env.ownerDo(http.MethodPost, "/acp/v1/delivery-groups/"+grp.Group.ID+"/decision/import", string(futureBody), uuid.NewV4().String(), 409)

	var finalGrp domain.DeliveryGroupDetail
	env.mustDecode(env.ownerDo(http.MethodGet, "/acp/v1/delivery-groups/"+grp.Group.ID, "", "", 200), &finalGrp)
	if finalGrp.Group.Version != 2 || finalGrp.Group.DecisionSource != domain.DeliveryDecisionSourceOwner ||
		finalGrp.Group.ResolvedStrategy != domain.DeliveryGroupingStrategySinglePR {
		t.Fatalf("stale or speculative import overwrote concurrent owner decision: %+v", finalGrp.Group)
	}
}

func closeOpenRequestForTest(
	t *testing.T,
	env *apiDeliveryGroupEnv,
	req domain.Request,
	card domain.RequestCard,
	coordCred, devCred app.RequestCredential,
	fileName, content string,
) {
	t.Helper()
	doAPIRequestWithAuth(t, env.handler, http.MethodPost, "/acp/v1/requests/"+req.ID+"/cards/"+card.ID+"/transition",
		`{"state":"development","expected_version":1}`, uuid.NewV4().String(), devCred.Token, devCred.Participant, 200)
	if err := os.WriteFile(filepath.Join(req.Workspace.Path, fileName), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	runAPIGit(t, req.Workspace.Path, "add", fileName)
	runAPIGit(t, req.Workspace.Path, "commit", "-m", "close "+fileName)
	rev := runAPIGit(t, req.Workspace.Path, "rev-parse", "HEAD")
	doAPIRequestWithAuth(t, env.handler, http.MethodPost, "/acp/v1/requests/"+req.ID+"/cards/"+card.ID+"/transition",
		`{"state":"review","expected_version":2,"revision":"`+rev+`"}`, uuid.NewV4().String(), devCred.Token, devCred.Participant, 200)
	doAPIRequestWithAuth(t, env.handler, http.MethodPost, "/acp/v1/requests/"+req.ID+"/cards/"+card.ID+"/transition",
		`{"state":"review","review_action":"accept","expected_version":3,"reason":"accepted"}`, uuid.NewV4().String(), coordCred.Token, coordCred.Participant, 200)
	doAPIRequestWithAuth(t, env.handler, http.MethodPost, "/acp/v1/requests/"+req.ID+"/close",
		`{"revision":"`+rev+`","verification":"ok","summary":"closed"}`, uuid.NewV4().String(), coordCred.Token, coordCred.Participant, 200)
}

// Observable failure & coverage gap (adversarial-1):
// Previously, ShowGroup/ShowUnit, InspectGroupGit, report enrichment,
// BuildDecisionPacket, and ImportAgentDecision did not verify ready-member
// workspace bindings and commit objects against the group's pinned source
// repository (X) before trusting Git data. Changing projects.root_path X->Y or
// replacing directory X on disk with another Git repo at the exact same path
// (same common-dir string X/.git) could leak host paths, trust impostor Git
// heads as healthy/ready, or accept decision packets against a substituted repo.
// No existing HTTP test changed projects.root_path X->Y, attempted mixing X+Y
// members via HTTP, or replaced directory X on disk at the same path.
func TestDeliveryGroupsPinnedSourceRepoRootChangeMixAndSubstitutionOverHTTP(t *testing.T) {
	env := newAPIDeliveryGroupEnv(t, false, false)
	repoX := env.repo
	mainX := env.mainHead()
	reqA, _ := env.createAcceptedRequest("Task A on X", "a.txt", "alpha\n")
	reqB, _ := env.createAcceptedRequest("Task B on X", "b.txt", "beta\n")

	var grp domain.DeliveryGroupDetail
	env.mustDecode(env.ownerDo(http.MethodPost, "/acp/v1/projects/"+env.projectID+"/delivery-groups",
		`{"selection_kind":"request_list","requested_mode":"auto","members":[{"request_id":"`+reqA+`"},{"request_id":"`+reqB+`"}]}`,
		uuid.NewV4().String(), 200), &grp)

	// Switch the project's root_path from X to a distinct temporary repository Y.
	repoY := initAPIGitRepo(t)
	if err := os.WriteFile(filepath.Join(repoY, "y-only.txt"), []byte("from Y\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runAPIGit(t, repoY, "add", "y-only.txt")
	runAPIGit(t, repoY, "commit", "-m", "commit on Y")
	mainY := runAPIGit(t, repoY, "rev-parse", "refs/heads/main")
	if mainY == mainX {
		t.Fatal("expected repoY main head to differ from repoX")
	}
	env.ownerDo(http.MethodPatch, "/v1/projects/"+env.projectID,
		`{"root_path":"`+repoY+`","expected_version":1}`, uuid.NewV4().String(), 200)

	// Mixing a request from X with a newly created request on Y MUST fail 409 without leaking host paths.
	var reqY domain.Request
	env.mustDecode(env.ownerDo(http.MethodPost, "/acp/v1/requests",
		`{"project_id":"`+env.projectID+`","goal":"Task on Y"}`, uuid.NewV4().String(), 200), &reqY)
	mixErr := env.ownerDo(http.MethodPost, "/acp/v1/projects/"+env.projectID+"/delivery-groups",
		`{"selection_kind":"request_list","requested_mode":"separate_prs","members":[{"request_id":"`+reqA+`"},{"request_id":"`+reqY.ID+`"}]}`,
		uuid.NewV4().String(), 409)
	assertNoRepoPathLeak(t, mixErr, repoX, repoY)

	// Pinned group on X must keep reading, deciding, and preparing against X while Y stays untouched.
	unitAID, importKey, importResp := verifyPinnedGroupWorksOnXAfterRootChangeOverHTTP(t, env, grp.Group.ID, mainX, mainY, repoX, repoY)

	// Export a valid packet+agent response on a second undecided auto group pinned to X
	// so we can verify decision-packet and decide-import fail closed upon on-disk substitution.
	var grpAuto domain.DeliveryGroupDetail
	env.mustDecode(env.ownerDo(http.MethodPost, "/acp/v1/projects/"+env.projectID+"/delivery-groups",
		`{"selection_kind":"request_list","requested_mode":"auto","members":[{"request_id":"`+reqA+`"},{"request_id":"`+reqB+`"}]}`,
		uuid.NewV4().String(), 200), &grpAuto)
	pktAutoRaw := env.ownerDo(http.MethodGet, "/acp/v1/delivery-groups/"+grpAuto.Group.ID+"/decision-packet", "", "", 200)
	assertNoRepoPathLeak(t, pktAutoRaw, repoX, repoY)
	respAuto := runIsolatedTestGroupingAgent(pktAutoRaw, "pinned-agent")

	// Grant isolation still blocks request-scoped agent credentials after X->Y root change.
	verifyGrantIsolationOnPinnedGroupEndpoints(t, env, reqA, grp.Group.ID, unitAID, grpAuto.Group.ID, respAuto, repoX, repoY)

	// Replace directory X on disk with an impostor repo at the EXACT same path X (same X/.git path string!).
	verifyImpostorRepoSubstitutionAtSamePathOverHTTP(t, env, grp.Group.ID, unitAID, importKey, importResp, grpAuto.Group.ID, respAuto, mainX, repoX, repoY)
}

func verifyPinnedGroupWorksOnXAfterRootChangeOverHTTP(
	t *testing.T,
	env *apiDeliveryGroupEnv,
	groupID, mainX, mainY, repoX, repoY string,
) (unitAID, importKey string, agentResp []byte) {
	t.Helper()
	showRaw := env.ownerDo(http.MethodGet, "/acp/v1/delivery-groups/"+groupID, "", "", 200)
	assertNoRepoPathLeak(t, showRaw, repoX, repoY)
	var show domain.DeliveryGroupDetail
	env.mustDecode(showRaw, &show)
	if show.Git == nil || !show.Git.Healthy || show.Git.LiveTargetHead != mainX {
		t.Fatalf("ShowGroup must inspect pinned repo X (%s), got %+v", mainX, show.Git)
	}

	gitRaw := env.ownerDo(http.MethodGet, "/acp/v1/delivery-groups/"+groupID+"/git", "", "", 200)
	assertNoRepoPathLeak(t, gitRaw, repoX, repoY)
	var gitInsp app.DeliveryGroupGitInspection
	env.mustDecode(gitRaw, &gitInsp)
	if gitInsp.LiveTargetHead != mainX {
		t.Fatalf("GET /git must inspect pinned repo X (%s), got %+v", mainX, gitInsp)
	}

	pktRaw := env.ownerDo(http.MethodGet, "/acp/v1/delivery-groups/"+groupID+"/decision-packet", "", "", 200)
	assertNoRepoPathLeak(t, pktRaw, repoX, repoY)
	var pkt domain.DeliveryGroupDecisionPacket
	env.mustDecode(pktRaw, &pkt)
	if pkt.LiveTargetHead != mainX || len(pkt.Members) != 2 || !slices.Equal(pkt.Members[0].ChangedFiles, []string{"a.txt"}) {
		t.Fatalf("decision-packet must use pinned repo X (%s), got %+v", mainX, pkt)
	}

	agentResp = runIsolatedTestGroupingAgent(pktRaw, "agent-on-x")
	importKey = uuid.NewV4().String()
	impRaw := env.ownerDo(http.MethodPost, "/acp/v1/delivery-groups/"+groupID+"/decision/import", string(agentResp), importKey, 200)
	assertNoRepoPathLeak(t, impRaw, repoX, repoY)
	var decided domain.DeliveryGroupDetail
	env.mustDecode(impRaw, &decided)
	if decided.Git == nil || !decided.Git.Healthy || decided.Git.LiveTargetHead != mainX {
		t.Fatalf("ImportAgentDecision must enrich against pinned repo X (%s), got %+v", mainX, decided.Git)
	}

	prepRaw := env.ownerDo(http.MethodPost, "/acp/v1/delivery-groups/"+groupID+"/prepare", `{}`, uuid.NewV4().String(), 200)
	assertNoRepoPathLeak(t, prepRaw, repoX, repoY)
	var prep app.PrepareDeliveryGroupReport
	env.mustDecode(prepRaw, &prep)
	if prep.Group.Status != domain.DeliveryGroupStatusReady || prep.Group.Git == nil || !prep.Group.Git.Healthy || prep.Group.Git.LiveTargetHead != mainX {
		t.Fatalf("PrepareGroup must assemble and report against pinned repo X (%s), got status=%s git=%+v", mainX, prep.Group.Status, prep.Group.Git)
	}
	unitAID = prep.Group.Units[0].Unit.ID
	unitRaw := env.ownerDo(http.MethodGet, "/acp/v1/delivery-groups/"+groupID+"/units/"+unitAID, "", "", 200)
	assertNoRepoPathLeak(t, unitRaw, repoX, repoY)
	var unitDetail domain.DeliveryUnitDetail
	env.mustDecode(unitRaw, &unitDetail)
	if unitDetail.ReadinessState != domain.DeliveryUnitReadinessReady || unitDetail.Git == nil ||
		unitDetail.Git.LiveTargetHead != mainX || !unitDetail.Git.DeliveryBranchMatches {
		t.Fatalf("ShowUnit must reflect pinned repo X (%s), got %+v", mainX, unitDetail)
	}

	// Repo Y must remain completely untouched (same main, zero artel/delivery refs).
	assertAPIRepoUntouched(t, repoY, mainY)
	return unitAID, importKey, agentResp
}

func assertAPIRepoUntouched(t *testing.T, repo, expectedMain string) {
	t.Helper()
	if got := runAPIGit(t, repo, "rev-parse", "refs/heads/main"); got != expectedMain {
		t.Fatalf("repo main changed: %s -> %s", expectedMain, got)
	}
	if refs := runAPIGit(t, repo, "for-each-ref", "refs/heads/artel/delivery"); refs != "" {
		t.Fatalf("repo must not receive delivery branches, got %q", refs)
	}
}

func verifyGrantIsolationOnPinnedGroupEndpoints(
	t *testing.T,
	env *apiDeliveryGroupEnv,
	reqID, groupID, unitID, autoGroupID string,
	agentResp []byte,
	repoX, repoY string,
) {
	t.Helper()
	cred := env.issueCredential(reqID, "coordinator")
	checks := []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodGet, "/acp/v1/delivery-groups/" + groupID, ""},
		{http.MethodGet, "/acp/v1/delivery-groups/" + groupID + "/units/" + unitID, ""},
		{http.MethodGet, "/acp/v1/delivery-groups/" + groupID + "/git", ""},
		{http.MethodGet, "/acp/v1/delivery-groups/" + autoGroupID + "/decision-packet", ""},
		{http.MethodPost, "/acp/v1/delivery-groups/" + autoGroupID + "/decision/import", string(agentResp)},
		{http.MethodPost, "/acp/v1/delivery-groups/" + groupID + "/prepare", `{}`},
	}
	for _, tc := range checks {
		key := ""
		if tc.method == http.MethodPost {
			key = uuid.NewV4().String()
		}
		raw := doAPIRequestWithAuth(t, env.handler, tc.method, tc.path, tc.body, key, cred.Token, cred.Participant, 401)
		assertNoRepoPathLeak(t, raw, repoX, repoY)
	}
}

func verifyImpostorRepoSubstitutionAtSamePathOverHTTP(
	t *testing.T,
	env *apiDeliveryGroupEnv,
	groupID, unitAID, importKey string,
	importResp []byte,
	autoGroupID string,
	respAuto []byte,
	mainX, repoX, repoY string,
) {
	t.Helper()
	impostor, impostorHead, backupX, restore := swapAPIRepoWithImpostor(t, repoX)
	defer restore()

	assertSubstitutedGroupAndUnitDegradedOverHTTP(t, env, groupID, unitAID, importKey, importResp, impostorHead, repoX, repoY, backupX, impostor)
	assertSubstitutedMutationsRejectedOverHTTP(t, env, groupID, autoGroupID, respAuto, repoX, repoY, backupX, impostor)

	restore()

	var recovered domain.DeliveryGroupDetail
	env.mustDecode(env.ownerDo(http.MethodGet, "/acp/v1/delivery-groups/"+groupID, "", "", 200), &recovered)
	if recovered.Status != domain.DeliveryGroupStatusReady || recovered.Git == nil || !recovered.Git.Healthy || recovered.Git.LiveTargetHead != mainX {
		t.Fatalf("expected ShowGroup to recover to ready on restored repo X, got status=%s git=%+v", recovered.Status, recovered.Git)
	}
	var imported domain.DeliveryGroupDetail
	env.mustDecode(env.ownerDo(http.MethodPost, "/acp/v1/delivery-groups/"+autoGroupID+"/decision/import",
		string(respAuto), uuid.NewV4().String(), 200), &imported)
	if imported.Group.DecisionState != domain.DeliveryGroupDecisionDecided || imported.Git == nil || !imported.Git.Healthy {
		t.Fatalf("expected decide-import to succeed once real repo X is restored, got %+v", imported)
	}
}

func swapAPIRepoWithImpostor(t *testing.T, repoX string) (impostor, impostorHead, backupX string, restore func()) {
	t.Helper()
	impostor = initAPIGitRepo(t)
	if err := os.WriteFile(filepath.Join(impostor, "impostor.txt"), []byte("spoofed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runAPIGit(t, impostor, "add", "impostor.txt")
	runAPIGit(t, impostor, "commit", "-m", "impostor commit")
	impostorHead = runAPIGit(t, impostor, "rev-parse", "refs/heads/main")
	backupX = filepath.Join(filepath.Dir(repoX), "backup-repo-x")
	if err := os.Rename(repoX, backupX); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(impostor, repoX); err != nil {
		_ = os.Rename(backupX, repoX)
		t.Fatal(err)
	}
	restored := false
	restore = func() {
		if restored {
			return
		}
		restored = true
		if err := os.Rename(repoX, impostor); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(backupX, repoX); err != nil {
			t.Fatal(err)
		}
	}
	return impostor, impostorHead, backupX, restore
}

func assertSubstitutedGroupAndUnitDegradedOverHTTP(
	t *testing.T,
	env *apiDeliveryGroupEnv,
	groupID, unitAID, importKey string,
	importResp []byte,
	impostorHead string,
	secretPaths ...string,
) {
	t.Helper()
	showRaw := env.ownerDo(http.MethodGet, "/acp/v1/delivery-groups/"+groupID, "", "", 200)
	assertNoRepoPathLeak(t, showRaw, secretPaths...)
	var show domain.DeliveryGroupDetail
	env.mustDecode(showRaw, &show)
	assertDegradedIdentityGroup(t, show, impostorHead)
	if show.Units[0].ReadinessState != domain.DeliveryUnitReadinessGitDrift ||
		show.Units[0].Verification.State != domain.DeliveryUnitVerificationStale ||
		show.Units[0].Verification.Satisfied {
		t.Fatalf("ShowGroup unit must downgrade to git_drift+stale on substituted repo X, got %+v", show.Units[0])
	}

	unitRaw := env.ownerDo(http.MethodGet, "/acp/v1/delivery-groups/"+groupID+"/units/"+unitAID, "", "", 200)
	assertNoRepoPathLeak(t, unitRaw, secretPaths...)
	var unitDetail domain.DeliveryUnitDetail
	env.mustDecode(unitRaw, &unitDetail)
	if unitDetail.ReadinessState != domain.DeliveryUnitReadinessGitDrift ||
		unitDetail.Verification.State != domain.DeliveryUnitVerificationStale ||
		unitDetail.Git == nil || unitDetail.Git.LiveTargetHead != "" ||
		!strings.Contains(unitDetail.Git.Error, "project repository identity changed") {
		t.Fatalf("ShowUnit must fail closed on substituted repo X, got %+v", unitDetail)
	}

	replayRaw := env.ownerDo(http.MethodPost, "/acp/v1/delivery-groups/"+groupID+"/decision/import", string(importResp), importKey, 200)
	assertNoRepoPathLeak(t, replayRaw, secretPaths...)
	var replayed domain.DeliveryGroupDetail
	env.mustDecode(replayRaw, &replayed)
	assertDegradedIdentityGroup(t, replayed, impostorHead)
}

func assertDegradedIdentityGroup(t *testing.T, detail domain.DeliveryGroupDetail, impostorHead string) {
	t.Helper()
	if detail.Status == domain.DeliveryGroupStatusReady || detail.Git == nil || detail.Git.Healthy ||
		detail.Git.LiveTargetHead != "" || detail.Git.LiveTargetHead == impostorHead ||
		!strings.Contains(detail.Git.Error, "project repository identity changed") {
		t.Fatalf("group view must fail closed on substituted repo X, got status=%s git=%+v", detail.Status, detail.Git)
	}
}

func assertSubstitutedMutationsRejectedOverHTTP(
	t *testing.T,
	env *apiDeliveryGroupEnv,
	groupID, autoGroupID string,
	respAuto []byte,
	repoX string,
	otherPaths ...string,
) {
	t.Helper()
	secretPaths := append([]string{repoX}, otherPaths...)
	for _, tc := range []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodGet, "/acp/v1/delivery-groups/" + groupID + "/git", ""},
		{http.MethodPost, "/acp/v1/delivery-groups/" + groupID + "/prepare", `{}`},
		{http.MethodGet, "/acp/v1/delivery-groups/" + autoGroupID + "/decision-packet", ""},
		{http.MethodPost, "/acp/v1/delivery-groups/" + autoGroupID + "/decision/import", string(respAuto)},
	} {
		key := ""
		if tc.method == http.MethodPost {
			key = uuid.NewV4().String()
		}
		errRaw := env.ownerDo(tc.method, tc.path, tc.body, key, 409)
		assertNoRepoPathLeak(t, errRaw, secretPaths...)
		if !strings.Contains(string(errRaw), "project repository identity changed") {
			t.Fatalf("%s %s expected repository identity mismatch error, got %s", tc.method, tc.path, string(errRaw))
		}
	}
	if refsImp := runAPIGit(t, repoX, "for-each-ref", "refs/heads/artel/delivery"); refsImp != "" {
		t.Fatalf("impostor repo must not be mutated, got refs %q", refsImp)
	}
}

func assertNoRepoPathLeak(t *testing.T, body []byte, paths ...string) {
	t.Helper()
	text := string(body)
	for _, p := range paths {
		if p != "" && strings.Contains(text, p) {
			t.Fatalf("response leaked internal path %q: %s", p, text)
		}
	}
	if strings.Contains(text, "/.git") {
		t.Fatalf("response leaked internal .git path: %s", text)
	}
}
