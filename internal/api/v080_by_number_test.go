package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

func TestGetRequestByNumberContractAuthAndValidation(t *testing.T) {
	const ownerTok = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	st, raw := fixture(t)
	protected := Protect(ownerTok, "127.0.0.1:7331", raw)

	pBody, _ := json.Marshal(map[string]any{"name": "ByNumProj", "root_path": t.TempDir()})
	projID := overviewIDFromBody(t, request(t, raw, http.MethodPost, "/v1/projects", string(pBody), uuid.NewV4().String(), http.StatusCreated))
	reqBody := reqWithAuth(t, protected, ownerTok, http.MethodPost, "/acp/v1/requests",
		`{"project_id":"`+projID+`","goal":"Resolve by short_id","protocol_version":"review_flow_v1"}`, uuid.NewV4().String(), http.StatusOK)
	var created domain.Request
	if err := json.Unmarshal(reqBody, &created); err != nil {
		t.Fatal(err)
	}
	if created.ShortID <= 0 {
		t.Fatalf("expected positive short_id on created request, got %+v", created)
	}

	inst, err := st.RequestInstance(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	coordGrant := app.NewRequestCredential(ownerTok, inst, created.ID, domain.Coordinator)
	validPath := "/v1/requests/by-number/" + strconv.FormatInt(created.ShortID, 10)

	// 1. Auth rejections: missing token, participant grant token, owner token with agent headers -> 401.
	rNoAuth := httptest.NewRequestWithContext(t.Context(), http.MethodGet, validPath, nil)
	rNoAuth.Host = "127.0.0.1:7331"
	wNoAuth := httptest.NewRecorder()
	protected.ServeHTTP(wNoAuth, rNoAuth)
	if wNoAuth.Code != http.StatusUnauthorized {
		t.Fatalf("no auth: got %d want 401", wNoAuth.Code)
	}

	rAgent := httptest.NewRequestWithContext(t.Context(), http.MethodGet, validPath, nil)
	rAgent.Host = "127.0.0.1:7331"
	rAgent.Header.Set("Authorization", "Bearer "+coordGrant.Token)
	wAgent := httptest.NewRecorder()
	protected.ServeHTTP(wAgent, rAgent)
	if wAgent.Code != http.StatusUnauthorized {
		t.Fatalf("agent token: got %d want 401", wAgent.Code)
	}

	for _, hdr := range []string{"X-Artel-Participant", "X-Artel-Claim"} {
		rHdr := httptest.NewRequestWithContext(t.Context(), http.MethodGet, validPath, nil)
		rHdr.Host = "127.0.0.1:7331"
		rHdr.Header.Set("Authorization", "Bearer "+ownerTok)
		rHdr.Header.Set(hdr, domain.Coordinator)
		wHdr := httptest.NewRecorder()
		protected.ServeHTTP(wHdr, rHdr)
		if wHdr.Code != http.StatusUnauthorized {
			t.Fatalf("%s: got %d want 401", hdr, wHdr.Code)
		}
	}

	// 2. Owner valid request lookup -> 200 validated against strict OpenAPI oneOf contract.
	body := request(t, raw, http.MethodGet, validPath, "", "", http.StatusOK)
	var lookup domain.RequestNumberLookup
	if err := json.Unmarshal(body, &lookup); err != nil {
		t.Fatal(err)
	}
	if lookup.ShortID != created.ShortID || lookup.Kind != domain.RequestNumberKindRequest ||
		lookup.RequestShortID != created.ShortID || lookup.RequestID != created.ID ||
		lookup.ProjectID != projID || lookup.State != "todo" || lookup.CardID != "" {
		t.Fatalf("unexpected request lookup: %+v", lookup)
	}
	assertCardNumberLookupAndOpenAPI(t, st, raw, protected, ownerTok, projID, created)

	// 3. Unknown valid positive number -> 404.
	request(t, raw, http.MethodGet, "/v1/requests/by-number/999999", "", "", http.StatusNotFound)

	// 4. Non-canonical / invalid path values and stray query params -> 400.
	for _, bad := range []string{
		"/v1/requests/by-number/0",
		"/v1/requests/by-number/01",
		"/v1/requests/by-number/+1",
		"/v1/requests/by-number/-1",
		"/v1/requests/by-number/abc",
		"/v1/requests/by-number/9223372036854775808",
		validPath + "?extra=1",
	} {
		errBody := request(t, raw, http.MethodGet, bad, "", "", http.StatusBadRequest)
		if errMap := decodeRawErrorMap(t, errBody); errMap["code"] != "invalid_request" {
			t.Fatalf("%s: expected invalid_request, got %s", bad, errBody)
		}
	}
}

func assertCardNumberLookupAndOpenAPI(t *testing.T, st *store.Store, raw, protected http.Handler, ownerTok, projID string, created domain.Request) {
	t.Helper()
	if _, err := st.MutateRequest(t.Context(), store.RequestTarget{Action: "start", Actor: domain.Coordinator, RequestID: created.ID}, uuid.NewV4().String(), store.RequestInput{}); err != nil {
		t.Fatalf("start request: %v", err)
	}
	cardRes, err := st.MutateRequest(t.Context(), store.RequestTarget{Action: "add-card", Actor: domain.Coordinator, RequestID: created.ID}, uuid.NewV4().String(), store.RequestInput{Title: "Unique card number"})
	if err != nil {
		t.Fatalf("add-card: %v", err)
	}
	var card domain.RequestCard
	if err := json.Unmarshal(cardRes.Body, &card); err != nil {
		t.Fatal(err)
	}
	if card.ShortID != created.ShortID+1 {
		t.Fatalf("card short_id=%d want %d", card.ShortID, created.ShortID+1)
	}
	cardPath := "/v1/requests/by-number/" + strconv.FormatInt(card.ShortID, 10)
	cardLookupBody := request(t, raw, http.MethodGet, cardPath, "", "", http.StatusOK)
	var cardLookup domain.RequestNumberLookup
	if err := json.Unmarshal(cardLookupBody, &cardLookup); err != nil {
		t.Fatal(err)
	}
	if cardLookup.ShortID != card.ShortID || cardLookup.Kind != domain.RequestNumberKindCard ||
		cardLookup.RequestID != created.ID || cardLookup.RequestShortID != created.ShortID ||
		cardLookup.CardID != card.ID || cardLookup.CardTitle != "Unique card number" ||
		cardLookup.CardStage != "planned" || cardLookup.ProjectID != projID || cardLookup.State != "in_progress" {
		t.Fatalf("unexpected card lookup: %+v", cardLookup)
	}
	gotCardBody := reqWithAuth(t, protected, ownerTok, http.MethodGet, "/acp/v1/requests/"+created.ID+"/cards/"+card.ID, "", "", http.StatusOK)
	var gotCard domain.RequestCard
	if err := json.Unmarshal(gotCardBody, &gotCard); err != nil || gotCard.ShortID != card.ShortID {
		t.Fatalf("getWorkCard short_id=%d want %d err=%v", gotCard.ShortID, card.ShortID, err)
	}
	cardsPageBody := reqWithAuth(t, protected, ownerTok, http.MethodGet, "/acp/v1/requests/"+created.ID+"/cards", "", "", http.StatusOK)
	if !strings.Contains(string(cardsPageBody), `"short_id":`+strconv.FormatInt(card.ShortID, 10)) {
		t.Fatalf("listWorkCards missing short_id=%d: %s", card.ShortID, cardsPageBody)
	}
	kbBody := request(t, raw, http.MethodGet, "/v1/kanban/tasks?project_id="+projID, "", "", http.StatusOK)
	if !strings.Contains(string(kbBody), `"card_short_id":`+strconv.FormatInt(card.ShortID, 10)) {
		t.Fatalf("kanban tasks missing card_short_id=%d: %s", card.ShortID, kbBody)
	}
}
