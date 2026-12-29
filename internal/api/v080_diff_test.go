package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
)

func TestRequestDiffEndpointAuthContractAndValidation(t *testing.T) {
	const ownerTok = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	st, raw := fixture(t)
	protected := Protect(ownerTok, "127.0.0.1:7331", raw)

	pBody, _ := json.Marshal(map[string]any{"name": "DiffProj", "root_path": t.TempDir()})
	projID := overviewIDFromBody(t, request(t, raw, http.MethodPost, "/v1/projects", string(pBody), uuid.NewV4().String(), http.StatusCreated))
	reqID := overviewIDFromBody(t, reqWithAuth(t, protected, ownerTok, http.MethodPost, "/acp/v1/requests",
		`{"project_id":"`+projID+`","goal":"Inspect diff"}`, uuid.NewV4().String(), http.StatusOK))

	inst, err := st.RequestInstance(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	coordGrant := app.NewRequestCredential(ownerTok, inst, reqID, domain.Coordinator)
	diffPath := "/v1/requests/" + reqID + "/diff"

	// Unauthenticated, participant token, and agent headers -> 401.
	for _, tc := range []struct {
		name, tok, hdr string
	}{
		{"no_auth", "", ""},
		{"participant_token", coordGrant.Token, ""},
		{"participant_header", ownerTok, "X-Artel-Participant"},
		{"claim_header", ownerTok, "X-Artel-Claim"},
	} {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, diffPath, nil)
		r.Host = "127.0.0.1:7331"
		if tc.tok != "" {
			r.Header.Set("Authorization", "Bearer "+tc.tok)
		}
		if tc.hdr != "" {
			r.Header.Set(tc.hdr, domain.Coordinator)
		}
		w := httptest.NewRecorder()
		protected.ServeHTTP(w, r)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("%s: got %d want 401", tc.name, w.Code)
		}
	}

	// Owner valid local & chain queries validate against OpenAPI contract.
	for _, p := range []string{diffPath, diffPath + "?scope=local", diffPath + "?scope=chain"} {
		body := request(t, raw, http.MethodGet, p, "", "", http.StatusOK)
		var patch domain.RequestDiffPatch
		if err := json.Unmarshal(body, &patch); err != nil {
			t.Fatal(err)
		}
		if patch.RequestID != reqID {
			t.Fatalf("%s: request_id=%q want %q", p, patch.RequestID, reqID)
		}
	}

	// Bad scope / unknown query / non-UUID -> 400.
	for _, bad := range []string{
		diffPath + "?scope=all",
		diffPath + "?extra=1",
		"/v1/requests/not-a-uuid/diff",
	} {
		request(t, raw, http.MethodGet, bad, "", "", http.StatusBadRequest)
	}
}
