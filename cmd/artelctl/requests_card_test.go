package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

// Observable failure (Navigator Finding #6): `artelctl requests run-checks --card`
// returns []domain.CardAcceptanceRun (which has card_id and result_version rather
// than run_group_id); artelctl must validate and accept that card-scoped receipt
// instead of rejecting a committed server mutation as an invalid receipt.
func TestPrintRunChecksReceiptSupportsCardScopedAcceptanceRuns(t *testing.T) {
	key := uuid.NewV4().String()
	run := domain.CardAcceptanceRun{
		ID:            uuid.NewV4().String(),
		RequestID:     uuid.NewV4().String(),
		CardID:        uuid.NewV4().String(),
		ResultVersion: 2,
		CheckID:       "unit",
		State:         domain.AcceptanceCheckQueued,
	}
	raw, err := json.Marshal([]domain.CardAcceptanceRun{run})
	if err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	if rc := printRequestPostReceipt("run-checks", true, raw, key, &out, &errOut); rc != 0 {
		t.Fatalf("expected card-scoped run-checks receipt to succeed, rc=%d out=%q err=%q", rc, out.String(), errOut.String())
	}
	if !strings.Contains(out.String(), run.ID) {
		t.Fatalf("expected receipt output to include run ID %s, got %q", run.ID, out.String())
	}

	// Malformed card-scoped run-checks receipt (missing card_id / result_version=0) must fail closed.
	bad := run
	bad.ResultVersion = 0
	badRaw, _ := json.Marshal([]domain.CardAcceptanceRun{bad})
	out.Reset()
	errOut.Reset()
	if rc := printRequestPostReceipt("run-checks", true, badRaw, key, &out, &errOut); rc == 0 {
		t.Fatalf("expected invalid card-scoped run-checks receipt to fail closed, out=%q", out.String())
	}
}

// Observable failure (Navigator e33a3d4 Finding #3): MCP artel_run_checks must
// allow omitting revision when card is provided (for deliverable_kind=artifact
// cards in task_result_v1) while still requiring revision for request-level checks.
func TestMCPRunChecksArtifactCardAllowsOmittedRevision(t *testing.T) {
	cardID := uuid.NewV4().String()
	// Card-scoped without revision succeeds and builds empty JSON object body.
	body, err := buildMCPRunChecksBody(map[string]json.RawMessage{
		"card": json.RawMessage(`"` + cardID + `"`),
	})
	if err != nil {
		t.Fatalf("expected card-scoped artel_run_checks without revision to succeed, got %v", err)
	}
	if _, hasRev := body["revision"]; hasRev {
		t.Fatalf("expected omitted revision in artifact check body, got %+v", body)
	}
	// Card-scoped with Git revision includes revision cleanly.
	sha := strings.Repeat("a", 40)
	bodyGit, err := buildMCPRunChecksBody(map[string]json.RawMessage{
		"card":     json.RawMessage(`"` + cardID + `"`),
		"revision": json.RawMessage(`"` + sha + `"`),
	})
	if err != nil || bodyGit["revision"] != sha {
		t.Fatalf("expected card-scoped Git revision %q, got %+v err=%v", sha, bodyGit, err)
	}
	// Request-level without card AND without revision still fails closed!
	if _, err := buildMCPRunChecksBody(map[string]json.RawMessage{}); err == nil {
		t.Fatal("expected request-level artel_run_checks without revision to fail")
	}
	// Card-scoped with card_versions must fail closed (card_versions is request-level only).
	if _, err := buildMCPRunChecksBody(map[string]json.RawMessage{
		"card":          json.RawMessage(`"` + cardID + `"`),
		"card_versions": json.RawMessage(`["` + cardID + `@1"]`),
	}); err == nil {
		t.Fatal("expected card-scoped artel_run_checks with card_versions to fail closed")
	}
	// Card-scoped with valid expected_result_version includes it; invalid <=0 or without card fails closed.
	bodyVer, err := buildMCPRunChecksBody(map[string]json.RawMessage{
		"card":                    json.RawMessage(`"` + cardID + `"`),
		"expected_result_version": json.RawMessage(`2`),
	})
	if err != nil || bodyVer["expected_result_version"] != int64(2) {
		t.Fatalf("expected card-scoped expected_result_version=2, got %+v err=%v", bodyVer, err)
	}
	if _, err := buildMCPRunChecksBody(map[string]json.RawMessage{
		"revision":                json.RawMessage(`"` + sha + `"`),
		"expected_result_version": json.RawMessage(`1`),
	}); err == nil {
		t.Fatal("expected request-level expected_result_version without card to fail closed")
	}
}

// Observable failure (Revmux #1 / Navigator t2h #1): artel_add_card MCP schema
// MUST advertise spec.acceptance_criteria as a string (matching domain.TaskSpec
// and OpenAPI), and buildMCPAddCardBody MUST decode a full schema-conforming
// task_result_v1 spec without error. Also verifies artel_card_results pagination.
func TestMCPAddCardSchemaMatchesTaskSpecDecoderAndCardResultsQuery(t *testing.T) {
	var addSpec *mcpToolSpec
	for i := range mcpToolCatalog {
		if mcpToolCatalog[i].Name == "artel_add_card" {
			addSpec = &mcpToolCatalog[i]
			break
		}
	}
	if addSpec == nil {
		t.Fatal("artel_add_card tool spec missing")
	}
	props := addSpec.Schema["properties"].(map[string]any)
	specSchema := props["spec"].(map[string]any)
	specProps := specSchema["properties"].(map[string]any)
	acSchema := specProps["acceptance_criteria"].(map[string]any)
	if acSchema["type"] != "string" {
		t.Fatalf("expected spec.acceptance_criteria schema type=string, got %+v", acSchema)
	}

	body, err := buildMCPAddCardBody(map[string]json.RawMessage{
		"title": json.RawMessage(`"Implement parser"`),
		"spec": json.RawMessage(`{
			"subject": "parser",
			"expected_result": "verified parser commit",
			"deliverable_kind": "git",
			"delivery_target": "local",
			"acceptance_criteria": "passes unit tests",
			"verification_method": "go test ./..."
		}`),
	})
	if err != nil {
		t.Fatalf("expected schema-conforming task_result_v1 spec to decode cleanly, got %v", err)
	}
	specVal, ok := body["spec"].(*domain.TaskSpec)
	if !ok || specVal == nil || specVal.AcceptanceCriteria != "passes unit tests" {
		t.Fatalf("unexpected decoded TaskSpec: %#v", body["spec"])
	}

	q, err := buildMCPQuery("artel_card_results", map[string]json.RawMessage{
		"card":    json.RawMessage(`"` + uuid.NewV4().String() + `"`),
		"after":   json.RawMessage(`2`),
		"limit":   json.RawMessage(`10`),
		"version": json.RawMessage(`3`),
	})
	if err != nil || q.Get("after") != "2" || q.Get("limit") != "10" || q.Get("version") != "3" {
		t.Fatalf("unexpected artel_card_results query: %v err=%v", q, err)
	}
}
