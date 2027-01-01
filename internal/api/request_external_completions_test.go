package api

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

func doExternalCompletionAPI(t *testing.T, h http.Handler, method, path, body, key, bearer, participant, claim string, wantStatus int) []byte {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), method, path, bytes.NewBufferString(body))
	req.Host = "127.0.0.1:7331"
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if participant != "" {
		req.Header.Set("X-Artel-Participant", participant)
	}
	if claim != "" {
		req.Header.Set("X-Artel-Claim", claim)
	}
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	original := req.Clone(req.Context())
	original.Body = io.NopCloser(bytes.NewBufferString(body))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != wantStatus {
		t.Fatalf("%s %s: status=%d want %d body=%s", method, path, w.Code, wantStatus, w.Body.String())
	}
	checkContract(t, original, w)
	return w.Body.Bytes()
}

func seedBlockedRequestForExternalAPI(t *testing.T, s *store.Store, h http.Handler, ownerBearer string) (req domain.Request, card domain.RequestCard, claimID string) {
	t.Helper()
	projectID := eventProject(t, s)
	createBody := doExternalCompletionAPI(t, h, http.MethodPost, "/acp/v1/requests",
		`{"project_id":"`+projectID+`","goal":"External completion API contract test","protocol_version":"review_flow_v1"}`,
		uuid.NewV4().String(), ownerBearer, "", "", http.StatusOK)
	if err := json.Unmarshal(createBody, &req); err != nil {
		t.Fatal(err)
	}
	claim, err := s.ClaimACP(t.Context(), projectID)
	if err != nil || claim == nil {
		t.Fatalf("claim coordinator: %+v %v", claim, err)
	}
	if err := s.StartACPPrompt(t.Context(), claim, uuid.NewV4().String(), "test-profile"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.MutateRequest(t.Context(), store.RequestTarget{
		Action: "start", Actor: domain.Coordinator, RequestID: req.ID,
	}, uuid.NewV4().String(), store.RequestInput{}); err != nil {
		t.Fatal(err)
	}
	cardRes, err := s.MutateRequest(t.Context(), store.RequestTarget{
		Action: "add-card", Actor: domain.Coordinator, RequestID: req.ID,
	}, uuid.NewV4().String(), store.RequestInput{Title: "Card A"})
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(cardRes.Body, &card); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishACP(t.Context(), claim, "revmux limit reached"); err != nil {
		t.Fatal(err)
	}
	return req, card, claim.Claim
}

func assertExternalCompletionAPIAuthAndInputErrors(t *testing.T, s *store.Store, h http.Handler, ownerBearer, reqID, cardID, claimID, sha1 string) {
	t.Helper()
	instance, err := s.RequestInstance(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	coordGrant := app.NewRequestCredential(ownerBearer, instance, reqID, domain.Coordinator)
	devGrant := app.NewRequestCredential(ownerBearer, instance, reqID, cardID)
	claimGrant := app.NewClaimCredential(ownerBearer, instance, reqID, domain.Coordinator, claimID)

	path := "/acp/v1/requests/" + reqID + "/external-completion"
	validBody := `{"revision":"` + sha1 + `"}`

	doExternalCompletionAPI(t, h, http.MethodPut, path, validBody, uuid.NewV4().String(), "", "", "", http.StatusUnauthorized)
	doExternalCompletionAPI(t, h, http.MethodPut, path, validBody, uuid.NewV4().String(), strings.Repeat("0", 64), "", "", http.StatusUnauthorized)
	doExternalCompletionAPI(t, h, http.MethodPut, path, validBody, uuid.NewV4().String(), coordGrant.Token, domain.Coordinator, "", http.StatusUnauthorized)
	doExternalCompletionAPI(t, h, http.MethodPut, path, validBody, uuid.NewV4().String(), devGrant.Token, cardID, "", http.StatusUnauthorized)
	doExternalCompletionAPI(t, h, http.MethodPut, path, validBody, uuid.NewV4().String(), claimGrant.Token, domain.Coordinator, claimID, http.StatusUnauthorized)
	doExternalCompletionAPI(t, h, http.MethodPut, path, validBody, uuid.NewV4().String(), ownerBearer, domain.Coordinator, "", http.StatusUnauthorized)
	doExternalCompletionAPI(t, h, http.MethodPut, path, validBody, uuid.NewV4().String(), ownerBearer, "", claimID, http.StatusUnauthorized)

	for _, badBody := range []string{
		`{}`,
		`{"revision":"abc1234"}`,
		`{"revision":"` + strings.Repeat("D", 40) + `"}`,
		`{"revision":"` + sha1 + `","assistance_source":""}`,
		`{"revision":"` + sha1 + `","assistance_source":null}`,
		`{"revision":"` + sha1 + `","assistance_source":"owner"}`,
		`{"revision":"` + sha1 + `","note":"free text forbidden"}`,
		`{"revision":"` + sha1 + `","summary":"not allowed"}`,
		`{"revision":"` + sha1 + `","reason":"not allowed"}`,
	} {
		doExternalCompletionAPI(t, h, http.MethodPut, path, badBody, uuid.NewV4().String(), ownerBearer, "", "", http.StatusBadRequest)
	}
	doExternalCompletionAPI(t, h, http.MethodPut, path, validBody, "", ownerBearer, "", "", http.StatusBadRequest)
	doExternalCompletionAPI(t, h, http.MethodPut, path+"?extra=1", validBody, uuid.NewV4().String(), ownerBearer, "", "", http.StatusBadRequest)
	doExternalCompletionAPI(t, h, http.MethodPut, "/acp/v1/requests/not-a-uuid/external-completion", validBody, uuid.NewV4().String(), ownerBearer, "", "", http.StatusBadRequest)
	doExternalCompletionAPI(t, h, http.MethodPut, "/acp/v1/requests/"+uuid.NewV4().String()+"/external-completion", validBody, uuid.NewV4().String(), ownerBearer, "", "", http.StatusNotFound)
}

func assertExternalCompletionAPIStatsAfter(t *testing.T, h http.Handler, ownerBearer, reqID string, created domain.ExternalCompletion) {
	t.Helper()
	afterRaw := doExternalCompletionAPI(t, h, http.MethodGet, "/v1/stats/requests/"+reqID, "", "", ownerBearer, "", "", http.StatusOK)
	var afterStats store.RequestMetricsReport
	if err := json.Unmarshal(afterRaw, &afterStats); err != nil {
		t.Fatal(err)
	}
	if afterStats.ExternalCompletion == nil || *afterStats.ExternalCompletion != created {
		t.Fatalf("stats external_completion=%+v want %+v", afterStats.ExternalCompletion, created)
	}
	if afterStats.Flow.State != "in_progress" || afterStats.Flow.CompletedAt != nil || afterStats.Live.Counts.BlockedAssignments != 1 {
		t.Fatalf("stats lifecycle/block altered: flow=%+v live=%+v", afterStats.Flow, afterStats.Live.Counts)
	}
	if afterStats.Autonomy.OwnerMessages != 0 || afterStats.Autonomy.ConfirmedOperationalRecoveries != 0 || afterStats.Autonomy.CompletedWithoutRecordedOwnerHelp != nil {
		t.Fatalf("stats autonomy altered: %+v", afterStats.Autonomy)
	}
}

func TestRequestExternalCompletionAPIAuthContractRepeatAndConflict(t *testing.T) {
	s, rawHandler := fixture(t)
	ownerBearer := strings.Repeat("9", 64)
	h := Protect(ownerBearer, "127.0.0.1:7331", rawHandler)

	req, card, claimID := seedBlockedRequestForExternalAPI(t, s, h, ownerBearer)
	sha1 := strings.Repeat("d", 40)
	sha1Other := strings.Repeat("e", 40)
	path := "/acp/v1/requests/" + req.ID + "/external-completion"
	validBody := `{"revision":"` + sha1 + `"}`

	beforeRaw := doExternalCompletionAPI(t, h, http.MethodGet, "/v1/stats/requests/"+req.ID, "", "", ownerBearer, "", "", http.StatusOK)
	var beforeStats store.RequestMetricsReport
	if err := json.Unmarshal(beforeRaw, &beforeStats); err != nil {
		t.Fatal(err)
	}
	if beforeStats.ExternalCompletion != nil || beforeStats.Live.Counts.BlockedAssignments != 1 {
		t.Fatalf("unexpected pre-record stats: ext=%+v blocked=%d", beforeStats.ExternalCompletion, beforeStats.Live.Counts.BlockedAssignments)
	}

	assertExternalCompletionAPIAuthAndInputErrors(t, s, h, ownerBearer, req.ID, card.ID, claimID, sha1)

	key1 := uuid.NewV4().String()
	createdRaw := doExternalCompletionAPI(t, h, http.MethodPut, path, validBody, key1, ownerBearer, "", "", http.StatusCreated)
	var created domain.ExternalCompletion
	if err := json.Unmarshal(createdRaw, &created); err != nil {
		t.Fatal(err)
	}
	if created.RequestID != req.ID || created.Claimed.Revision != sha1 ||
		created.Claimed.AssistanceSource != domain.ExternalAssistanceUnknown ||
		created.Observed.RecordedByCredential != domain.RequestOwner || created.Observed.RecordedAt == "" {
		t.Fatalf("unexpected created record: %+v", created)
	}

	replayedRaw := doExternalCompletionAPI(t, h, http.MethodPut, path, validBody, key1, ownerBearer, "", "", http.StatusCreated)
	if string(replayedRaw) != string(createdRaw) {
		t.Fatalf("same-key replay mismatch: got %s want %s", string(replayedRaw), string(createdRaw))
	}

	repeatRaw := doExternalCompletionAPI(t, h, http.MethodPut, path,
		`{"revision":"`+sha1+`","assistance_source":"unknown"}`,
		uuid.NewV4().String(), ownerBearer, "", "", http.StatusOK)
	var repeated domain.ExternalCompletion
	if err := json.Unmarshal(repeatRaw, &repeated); err != nil {
		t.Fatal(err)
	}
	if repeated != created {
		t.Fatalf("repeat changed record: got %+v want %+v", repeated, created)
	}

	doExternalCompletionAPI(t, h, http.MethodPut, path, `{"revision":"`+sha1Other+`"}`, uuid.NewV4().String(), ownerBearer, "", "", http.StatusConflict)
	doExternalCompletionAPI(t, h, http.MethodPut, path, `{"revision":"`+sha1+`","assistance_source":"human"}`, uuid.NewV4().String(), ownerBearer, "", "", http.StatusConflict)

	assertExternalCompletionAPIStatsAfter(t, h, ownerBearer, req.ID, created)
	assertCloseExternalAPIOwnerScope(t, s, h, ownerBearer, req.ID, card.ID, claimID, sha1)
}

func assertCloseExternalAPIOwnerScope(t *testing.T, s *store.Store, h http.Handler, owner, reqID, cardID, claimID, revision string) {
	t.Helper()
	page, err := s.RequestEvents(t.Context(), store.RequestEventQuery{RequestID: reqID})
	if err != nil || len(page.Events) != 1 {
		t.Fatalf("blocked fixture has events %+v: %v", page, err)
	}
	instance, err := s.RequestInstance(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	path := "/acp/v1/requests/" + reqID + "/close-external"
	body := `{"reason":"finished externally","revision":"` + revision + `","block_event_id":"` + page.Events[0].EventID + `"}`
	for _, caller := range []struct{ token, participant, claim string }{
		{},
		{app.NewRequestCredential(owner, instance, reqID, domain.Coordinator).Token, domain.Coordinator, ""},
		{app.NewRequestCredential(owner, instance, reqID, cardID).Token, cardID, ""},
		{app.NewClaimCredential(owner, instance, reqID, domain.Coordinator, claimID).Token, domain.Coordinator, claimID},
		{owner, domain.Coordinator, ""},
		{owner, "", claimID},
	} {
		doExternalCompletionAPI(t, h, http.MethodPut, path, body, uuid.NewV4().String(), caller.token, caller.participant, caller.claim, http.StatusUnauthorized)
	}
	key := uuid.NewV4().String()
	nullCancelBody := `{"reason":"finished externally","revision":"` + revision + `","block_event_id":"` + page.Events[0].EventID + `","cancel_flow":null}`
	doExternalCompletionAPI(t, h, http.MethodPut, path, nullCancelBody, uuid.NewV4().String(), owner, "", "", http.StatusBadRequest)

	cancelBody := `{"reason":"finished externally","revision":"` + revision + `","block_event_id":"` + page.Events[0].EventID + `","cancel_flow":true}`
	created := doExternalCompletionAPI(t, h, http.MethodPut, path, cancelBody, key, owner, "", "", http.StatusOK)
	var closure domain.ExternalRequestClosure
	if err := json.Unmarshal(created, &closure); err != nil {
		t.Fatal(err)
	}
	if closure.FlowUnitID == "" || !closure.FlowCancelled || closure.FlowOutcomeAtClose != "cancelled" {
		t.Fatalf("expected atomic flow cancellation receipt, got %+v", closure)
	}
	replay := doExternalCompletionAPI(t, h, http.MethodPut, path, cancelBody, key, owner, "", "", http.StatusOK)
	if !bytes.Equal(created, replay) {
		t.Fatalf("replayed receipt changed: %s, %s", created, replay)
	}
	doExternalCompletionAPI(t, h, http.MethodPut, path, body, key, owner, "", "", http.StatusConflict)
	doExternalCompletionAPI(t, h, http.MethodGet, "/acp/v1/requests/"+reqID, "", "", owner, "", "", http.StatusOK)
	doExternalCompletionAPI(t, h, http.MethodGet, "/acp/v1/events?request_id="+reqID, "", "", owner, "", "", http.StatusOK)
}
