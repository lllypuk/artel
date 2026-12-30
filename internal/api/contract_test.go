package api

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/getkin/kin-openapi/openapi3filter"
	"github.com/getkin/kin-openapi/routers"
	"github.com/getkin/kin-openapi/routers/legacy"
)

var contractOnce sync.Once
var contractDoc *openapi3.T
var contractRtr routers.Router
var contractErr error

func contract(t *testing.T) *openapi3.T {
	t.Helper()
	contractOnce.Do(func() {
		loader := openapi3.NewLoader()
		loader.IsExternalRefsAllowed = true
		contractDoc, contractErr = loader.LoadFromFile(filepath.Join("..", "..", "api", "openapi.yaml"))
		if contractErr == nil {
			contractErr = contractDoc.Validate(context.Background())
		}
		if contractErr == nil {
			contractRtr, contractErr = legacy.NewRouter(contractDoc)
		}
	})
	if contractErr != nil {
		t.Fatal(contractErr)
	}
	return contractDoc
}

func contractRouter(t *testing.T) routers.Router {
	t.Helper()
	_ = contract(t)
	return contractRtr
}

func TestOpenAPIValid(t *testing.T) {
	_, h := fixture(t)
	request(t, h, "GET", "/healthz", "", "", 200)
	doc := contract(t)
	count := 0
	for _, p := range doc.Paths.Map() {
		count += len(p.Operations())
	}
	if count != 170 {
		t.Fatalf("operations: %d", count)
	}
	for _, check := range []struct{ schema, prop string }{
		{"ProjectConfiguredSummary", "revmux_codex_sandbox"},
		{"WorkspaceReadinessCheck", "object_format"},
	} {
		s := doc.Components.Schemas[check.schema]
		if s == nil || s.Value == nil || s.Value.Properties[check.prop] == nil || s.Value.Properties[check.prop].Value == nil {
			t.Fatalf("missing OpenAPI schema property %s.%s", check.schema, check.prop)
		}
		prop := s.Value.Properties[check.prop].Value
		if !prop.Nullable || !slices.Contains(prop.Enum, nil) {
			t.Fatalf("%s.%s must be nullable with unquoted YAML null in enum, got nullable=%v enum=%v", check.schema, check.prop, prop.Nullable, prop.Enum)
		}
	}
}

// Every request through the API test helper validates its response against the
// actual operation, including errors. Successful requests validate input too.
func checkContract(t *testing.T, r *http.Request, w *httptest.ResponseRecorder) {
	t.Helper()
	r = r.Clone(r.Context())
	r.URL.Scheme = "https"
	r.URL.Host = "127.0.0.1:7331"
	r.Host = r.URL.Host
	route, params, err := contractRouter(t).FindRoute(r)
	if err != nil {
		t.Fatal(err)
	}
	input := &openapi3filter.RequestValidationInput{Request: r, PathParams: params, Route: route, Options: &openapi3filter.Options{AuthenticationFunc: openapi3filter.NoopAuthenticationFunc}}
	if w.Code < 300 {
		if err = openapi3filter.ValidateRequest(t.Context(), input); err != nil {
			t.Fatalf("request contract: %v", err)
		}
	}
	output := &openapi3filter.ResponseValidationInput{RequestValidationInput: input, Status: w.Code, Header: w.Header(), Options: &openapi3filter.Options{IncludeResponseStatus: true}}
	output.SetBodyBytes(bytes.Clone(w.Body.Bytes()))
	if err = openapi3filter.ValidateResponse(t.Context(), output); err != nil {
		t.Fatalf("response contract: %v\n%s", err, w.Body)
	}
}
