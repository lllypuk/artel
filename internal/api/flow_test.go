package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/store"
)

func setupFlowAPIFixture(t *testing.T) (workAPI, app.RequestCredential) {
	t.Helper()
	f := workAPI{
		t:     t,
		path:  privateDBPath(t),
		owner: app.RequestCredential{Token: strings.Repeat("f", 64)},
	}
	f.reopen()
	t.Cleanup(func() { _ = f.store.Close() })
	f.project, _, _ = gitEventProject(t, f.store)

	obsToken := strings.Repeat("e", 64)
	if _, err := f.store.MutateObserver(t.Context(), store.ObserverOwnerMutation{
		ObserverID: uuid.NewV4().String(),
		Key:        uuid.NewV4().String(),
		Action:     "provision",
		Label:      "flow-observer",
		Verifier:   local.TokenVerifier(obsToken),
	}); err != nil {
		t.Fatal(err)
	}
	return f, app.RequestCredential{Token: obsToken}
}

// Observable failure: flow HTTP routes could bypass owner auth, leak free-text
// payloads, accept client as_of/unknown JSON fields, or fail to return 409
// stale_snapshot when facts change mid-pagination.
func TestFlowHTTPContractAuthPrivacyAndStaleSnapshot(t *testing.T) {
	f, obsCred := setupFlowAPIFixture(t)
	now := time.Now().UTC().Add(-2 * time.Hour)
	f.store.SetACPClock(func() time.Time { return now })

	r1 := workDecode[domain.Request](t, f.call(f.owner, http.MethodPost, "/acp/v1/requests", uuid.NewV4().String(), map[string]any{
		"project_id":         f.project,
		"goal":               "PRIVATE_FLOW_GOAL",
		"flow_target_branch": "main",
		"flow_timezone":      "UTC",
	}, http.StatusOK))
	if r1.FlowUnitID == "" {
		t.Fatal("expected flow_unit_id on created request")
	}
	coord := workDecode[app.RequestCredential](t, f.call(f.owner, http.MethodGet, "/acp/v1/requests/"+r1.ID+"/credentials/coordinator", "", nil, http.StatusOK))

	// Participant and observer tokens rejected on owner-only /v1/flow/* and /v1/stats/projects/*/flow.
	for _, bad := range []app.RequestCredential{coord, obsCred} {
		f.call(bad, http.MethodGet, "/v1/stats/projects/"+f.project+"/flow", "", nil, http.StatusUnauthorized)
		f.call(bad, http.MethodPost, "/v1/flow/"+r1.FlowUnitID+"/cancel", uuid.NewV4().String(), map[string]any{
			"request_id": r1.ID, "reason": "nope",
		}, http.StatusUnauthorized)
	}

	// Start request, ask a private question, answer with responder_kind; participant cannot set responder_kind.
	now = now.Add(5 * time.Minute)
	f.call(coord, http.MethodPost, "/acp/v1/requests/"+r1.ID+"/start", uuid.NewV4().String(), map[string]any{}, http.StatusOK)
	dec := workDecode[domain.RequestDecision](t, f.call(coord, http.MethodPost, "/acp/v1/requests/"+r1.ID+"/decisions", uuid.NewV4().String(), map[string]any{
		"question": "PRIVATE_QUESTION_SECRET", "scope": "request", "options": []string{"A", "B"}, "recommendation": "A",
	}, http.StatusOK))
	f.call(coord, http.MethodPost, "/acp/v1/requests/"+r1.ID+"/channel", uuid.NewV4().String(), map[string]any{
		"recipient": "owner", "text": "spoof", "responder_kind": "human",
	}, http.StatusForbidden)
	now = now.Add(5 * time.Minute)
	f.call(f.owner, http.MethodPost, "/acp/v1/requests/"+r1.ID+"/decisions/"+dec.ID+"/answer", uuid.NewV4().String(), map[string]any{
		"choice": "A", "responder_kind": "human",
	}, http.StatusOK)

	// External check start + finish via HTTP.
	baseSHA := strings.Repeat("0", 40)
	headSHA := strings.Repeat("1", 40)
	now = now.Add(2 * time.Minute)
	chk := workDecode[domain.FlowCheck](t, f.call(f.owner, http.MethodPost, "/v1/flow/"+r1.FlowUnitID+"/checks", uuid.NewV4().String(), map[string]any{
		"request_id": r1.ID, "kind": "pre_mr", "attempt": 1, "base_revision": baseSHA, "head_revision": headSHA,
	}, http.StatusCreated))
	now = now.Add(3 * time.Minute)
	f.call(f.owner, http.MethodPost, "/v1/flow/"+r1.FlowUnitID+"/checks/"+chk.ID+"/finish", uuid.NewV4().String(), map[string]any{
		"outcome": "passed",
	}, http.StatusOK)

	assertFlowStatsValidationPrivacyAndStale(t, f, r1, now)
}

func assertFlowStatsValidationPrivacyAndStale(t *testing.T, f workAPI, r1 domain.Request, now time.Time) {
	t.Helper()
	// Client as_of, duplicate params, and unknown JSON fields are rejected 400.
	f.call(f.owner, http.MethodGet, "/v1/stats/projects/"+f.project+"/flow?as_of="+now.Format(time.RFC3339Nano), "", nil, http.StatusBadRequest)
	f.call(f.owner, http.MethodGet, "/v1/stats/projects/"+f.project+"/flow?bucket=day&bucket=week", "", nil, http.StatusBadRequest)
	f.call(f.owner, http.MethodPost, "/v1/flow/"+r1.FlowUnitID+"/cancel", uuid.NewV4().String(), map[string]any{
		"request_id": r1.ID, "reason": "x", "unknown_field": true,
	}, http.StatusBadRequest)

	// Read flow report with unit history; verify no private text leaks.
	raw := f.call(f.owner, http.MethodGet, "/v1/stats/projects/"+f.project+"/flow?unit="+r1.FlowUnitID, "", nil, http.StatusOK)
	bodyStr := string(raw)
	for _, secret := range []string{"PRIVATE_FLOW_GOAL", "PRIVATE_QUESTION_SECRET", f.owner.Token} {
		if strings.Contains(bodyStr, secret) {
			t.Fatalf("flow stats leaked sensitive token/text %q", secret)
		}
	}
	var rep store.ProjectFlowMetricsReport
	if err := json.Unmarshal(raw, &rep); err != nil {
		t.Fatal(err)
	}
	if rep.SnapshotID == "" || rep.Unit == nil || len(rep.Unit.Attempts) != 1 || len(rep.Unit.Attempts[0].ExternalChecks) != 1 {
		t.Fatalf("unexpected flow unit report: %+v", rep)
	}

	// Mutating flow accounting (cancel) makes the previous snapshot stale -> HTTP 409 stale_snapshot.
	f.call(f.owner, http.MethodPost, "/v1/flow/"+r1.FlowUnitID+"/cancel", uuid.NewV4().String(), map[string]any{
		"request_id": r1.ID, "reason": "PRIVATE_CANCEL_REASON",
	}, http.StatusOK)
	staleRaw := f.call(f.owner, http.MethodGet, "/v1/stats/projects/"+f.project+"/flow?snapshot="+rep.SnapshotID+"&list=wip", "", nil, http.StatusConflict)
	var apiErr domain.Error
	if err := json.Unmarshal(staleRaw, &apiErr); err != nil || apiErr.Code != "stale_snapshot" {
		t.Fatalf("expected 409 stale_snapshot, got %s err=%v", staleRaw, err)
	}
	// Explicitly empty flow creation options and continuation overrides are rejected 400.
	for _, body := range []map[string]any{
		{"project_id": f.project, "goal": "empty target", "flow_target_branch": ""},
		{"project_id": f.project, "goal": "empty tz", "flow_timezone": ""},
		{"project_id": f.project, "goal": "empty prev", "flow_previous_request": ""},
		{"project_id": f.project, "goal": "prev with empty target", "flow_previous_request": r1.ID, "flow_target_branch": ""},
	} {
		f.call(f.owner, http.MethodPost, "/acp/v1/requests", uuid.NewV4().String(), body, http.StatusBadRequest)
	}

	// Cancel reason must not leak into flow stats list either.
	listRaw := f.call(f.owner, http.MethodGet, "/v1/stats/projects/"+f.project+"/flow?list=cancelled", "", nil, http.StatusOK)
	if strings.Contains(string(listRaw), "PRIVATE_CANCEL_REASON") {
		t.Fatalf("flow stats leaked cancel reason: %s", listRaw)
	}
}
