package api

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
)

func TestObserverOpenAPI(t *testing.T) {
	doc, err := openapi3.NewLoader().LoadFromFile(filepath.Join("..", "..", "api", "observer-openapi.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if err = doc.Validate(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(doc.Info.Description, "Implemented opt-in observer pilot contract") ||
		!strings.Contains(doc.Info.Description, "Owner paths are also referenced from openapi.yaml") ||
		!strings.Contains(doc.Info.Description, "loopback HTTPS") {
		t.Fatal("observer contract must describe its implemented surfaces")
	}
	if len(doc.Servers) != 1 || doc.Servers[0].URL != "http://artel-observer" {
		t.Fatalf("observer Unix socket server changed: %+v", doc.Servers)
	}
	assertObserverOpenAPIPaths(t, doc)
	prune := doc.Paths.Find("/v1/observers/{observer_id}/prune").Post.RequestBody.Value
	if !prune.Required || prune.Content["application/json"].Schema.Ref != "#/components/schemas/PruneRequest" {
		t.Fatal("prune does not require the exact-set request")
	}
	runtime := doc.Components.Schemas["RuntimeProjection"].Value
	if !strings.Contains(strings.Join(runtime.Required, ","), "prune_eligible") || !runtime.Properties["prune_eligible"].Value.Type.Is("boolean") {
		t.Fatal("runtime projection must require boolean eligibility")
	}
	const id = "11111111-1111-4111-8111-111111111111"
	cases := []struct {
		name, schema, body string
		valid              bool
	}{
		{"registration", "Registration", `{"runtime_id":"` + id + `","pi_session_id":"` + id + `","reason":"startup","pi_version":"1.5.2","bridge_version":"0.0.0","cwd":"/fictional"}`, true},
		{"report", "Report", `{"runtime_id":"` + id + `","generation":1,"report_seq":1,"activity":"idle","tool_count":0,"lifecycle":"running"}`, true},
		{"no task completion", "Activity", `"completed"`, false},
		{"no tool text", "Report", `{"runtime_id":"` + id + `","generation":1,"report_seq":1,"activity":"idle","tool_count":0,"lifecycle":"running","output":"private"}`, false},
		{"no zero seq", "Report", `{"runtime_id":"` + id + `","generation":1,"report_seq":0,"activity":"idle","tool_count":0,"lifecycle":"running"}`, false},
		{"duplicate", "ReportResult", `{"runtime_id":"` + id + `","generation":1,"report_seq":1,"result":"duplicate"}`, true},
		{"prune exact", "PruneRequest", `{"expected_version":1,"expected_runtime_ids":["` + id + `"]}`, true},
		{"prune legacy", "PruneRequest", `{"expected_version":1}`, false},
		{"prune null", "PruneRequest", `{"expected_version":1,"expected_runtime_ids":null}`, false},
		{"prune empty", "PruneRequest", `{"expected_version":1,"expected_runtime_ids":[]}`, false},
		{"prune duplicate", "PruneRequest", `{"expected_version":1,"expected_runtime_ids":["` + id + `","` + id + `"]}`, false},
		{"negative version", "CAS", `{"expected_version":-1}`, false},
		{"unbind", "BindingRequest", `{"expected_version":0,"runtime_id":null,"project_id":null}`, true},
		{"mixed binding", "BindingRequest", `{"expected_version":0,"runtime_id":"` + id + `","project_id":null}`, false},
		{"no plaintext credential", "ProvisionRequest", `{"label":"Fixture","verifier":"plaintext"}`, false},
		{"no arbitrary navigation", "TerminalHint", `{"window_id":"` + id + `","session_id":"` + id + `","pane_id":"` + id + `","command":"sh"}`, false},
		{"non-BMP identifier at limit", "Identifier", `"` + strings.Repeat("🚀", 256) + `"`, true},
		{"non-BMP identifier over limit", "Identifier", `"` + strings.Repeat("🚀", 257) + `"`, false},
		{"no prefix id", "UUID", `"1111"`, false},
		{"no nil id", "UUID", `"00000000-0000-0000-0000-000000000000"`, false},
		{"no nil binding runtime", "BindingRequest", `{"expected_version":1,"runtime_id":"00000000-0000-0000-0000-000000000000","project_id":"` + id + `"}`, false},
		{"no nil binding project", "BindingRequest", `{"expected_version":1,"runtime_id":"` + id + `","project_id":"00000000-0000-0000-0000-000000000000"}`, false},
		{"retired", "Error", `{"error":"runtime_retired"}`, true},
		{"capacity", "Error", `{"error":"capacity_exceeded","capacity":"runtime_identities"}`, true},
		{"no error echo", "Error", `{"error":"unauthorized","token":"private"}`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var value any
			if err := json.Unmarshal([]byte(tc.body), &value); err != nil {
				t.Fatal(err)
			}
			err := doc.Components.Schemas[tc.schema].Value.VisitJSON(value)
			if (err == nil) != tc.valid {
				t.Fatalf("valid=%v: %v", tc.valid, err)
			}
		})
	}
}

func assertObserverOpenAPIPaths(t *testing.T, doc *openapi3.T) {
	t.Helper()
	ownerPaths := 0
	count := 0
	for path, item := range doc.Paths.Map() {
		if strings.HasPrefix(path, "/v1/") {
			ownerPaths++
			if len(item.Servers) != 1 || item.Servers[0].URL != "https://127.0.0.1:7331" ||
				!strings.Contains(strings.ToLower(item.Servers[0].Description), "verify daemon") {
				t.Fatalf("owner path %s must require verified loopback HTTPS: %+v", path, item.Servers)
			}
		} else if len(item.Servers) != 0 {
			t.Fatalf("observer Unix path %s must inherit Unix socket server: %+v", path, item.Servers)
		}
		for _, op := range item.Operations() {
			count++
			want := "OwnerBearer"
			if strings.HasPrefix(path, "/observer/") {
				want = "ObserverBearer"
			}
			if op.Security == nil || len(*op.Security) != 1 || len((*op.Security)[0]) != 1 {
				t.Fatalf("ambiguous auth for %s", path)
			}
			if _, ok := (*op.Security)[0][want]; !ok {
				t.Fatalf("incorrect surface for %s", path)
			}
		}
	}
	if ownerPaths != 5 {
		t.Fatalf("owner paths: %d", ownerPaths)
	}
	if count != 8 {
		t.Fatalf("operations: %d", count)
	}
}
