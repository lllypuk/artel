package api

import (
	"bytes"
	"net/http"
	"testing"
	"uuid"

	"github.com/getkin/kin-openapi/openapi3filter"
	"github.com/getkin/kin-openapi/routers/legacy"

	"github.com/lllypuk/artel/internal/app"
)

func TestOpenAPITechOpProfileOnlyAllowedForCandidateCheck(t *testing.T) {
	router, err := legacy.NewRouter(contract(t))
	if err != nil {
		t.Fatal(err)
	}
	reqID := uuid.NewV4().String()
	cardID := uuid.NewV4().String()
	rev := "1111111111111111111111111111111111111111"

	validateBody := func(body string) error {
		r, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://127.0.0.1:7331/acp/v1/requests/"+reqID+"/tech-ops", bytes.NewBufferString(body))
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Idempotency-Key", uuid.NewV4().String())
		route, params, err := router.FindRoute(r)
		if err != nil {
			t.Fatal(err)
		}
		return openapi3filter.ValidateRequest(t.Context(), &openapi3filter.RequestValidationInput{
			Request:    r,
			PathParams: params,
			Route:      route,
			Options:    &openapi3filter.Options{AuthenticationFunc: openapi3filter.NoopAuthenticationFunc},
		})
	}

	validCheck := `{"card_id":"` + cardID + `","expected_version":1,"revision":"` + rev + `","kind":"candidate_check","profile":"unit"}`
	if err := validateBody(validCheck); err != nil {
		t.Fatalf("candidate_check with profile must satisfy OpenAPI schema: %v", err)
	}
	validReview := `{"card_id":"` + cardID + `","expected_version":1,"revision":"` + rev + `","kind":"candidate_review"}`
	if err := validateBody(validReview); err != nil {
		t.Fatalf("candidate_review without profile must satisfy OpenAPI schema: %v", err)
	}
	invalidReviewWithProfile := `{"card_id":"` + cardID + `","expected_version":1,"revision":"` + rev + `","kind":"candidate_review","profile":"unit"}`
	if err := validateBody(invalidReviewWithProfile); err == nil {
		t.Fatal("OpenAPI schema MUST reject profile on candidate_review")
	}
}

func TestRequestReviewRejectsEmptyOrWhitespaceReviewScope(t *testing.T) {
	f := workAPI{t: t, path: privateDBPath(t), owner: app.RequestCredential{Token: "test-owner"}}
	f.reopen()
	t.Cleanup(func() { _ = f.store.Close() })
	reqID := uuid.NewV4().String()
	for _, scope := range []string{"", " ", " chain "} {
		f.call(f.owner, http.MethodPost, "/acp/v1/requests/"+reqID+"/reviews", uuid.NewV4().String(), map[string]any{
			"revision":     "1111111111111111111111111111111111111111",
			"verification": "ok",
			"review_scope": scope,
		}, http.StatusBadRequest)
	}
}

func TestHTTPTechOpsRejectsEmptyOrCandidateReviewProfile(t *testing.T) {
	f := workAPI{t: t, path: privateDBPath(t), owner: app.RequestCredential{Token: "test-owner"}}
	f.reopen()
	t.Cleanup(func() { _ = f.store.Close() })
	reqID := uuid.NewV4().String()
	cardID := uuid.NewV4().String()
	rev := "1111111111111111111111111111111111111111"
	for _, tc := range []struct {
		kind    string
		profile string
	}{
		{kind: "candidate_review", profile: ""},
		{kind: "candidate_review", profile: "unit"},
		{kind: "candidate_check", profile: ""},
	} {
		f.call(f.owner, http.MethodPost, "/acp/v1/requests/"+reqID+"/tech-ops", uuid.NewV4().String(), map[string]any{
			"card_id":          cardID,
			"expected_version": 1,
			"revision":         rev,
			"kind":             tc.kind,
			"profile":          tc.profile,
		}, http.StatusBadRequest)
	}
}
