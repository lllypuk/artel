package main

import (
	"bytes"
	"encoding/json"
	"testing"
	"uuid"
)

func TestMCPCoordinatorToolsExposeReviewScopeAndTechOpProfile(t *testing.T) {
	rev := "1111111111111111111111111111111111111111"
	cardID := uuid.NewV4().String()

	var revSpec, techSpec *mcpToolSpec
	for i := range mcpToolCatalog {
		switch mcpToolCatalog[i].Name {
		case "artel_request_review":
			revSpec = &mcpToolCatalog[i]
		case "artel_run_tech_op":
			techSpec = &mcpToolCatalog[i]
		}
	}
	if revSpec == nil {
		t.Fatal("artel_request_review tool spec missing")
	}
	if _, ok := revSpec.AllowedArgs["review_scope"]; !ok {
		t.Fatal("artel_request_review MUST allow review_scope in MCP AllowedArgs")
	}
	if techSpec == nil {
		t.Fatal("artel_run_tech_op tool spec missing")
	}
	if _, ok := techSpec.AllowedArgs["profile"]; !ok {
		t.Fatal("artel_run_tech_op MUST allow profile in MCP AllowedArgs")
	}

	raw := func(v any) json.RawMessage {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}

	revBody, err := buildMCPRequestReviewBody(map[string]json.RawMessage{
		"revision":     raw(rev),
		"verification": raw("chain ok"),
		"review_scope": raw("chain"),
	})
	if err != nil || revBody["review_scope"] != "chain" {
		t.Fatalf("buildMCPRequestReviewBody(chain): body=%+v err=%v", revBody, err)
	}
	if _, err := buildMCPRequestReviewBody(map[string]json.RawMessage{
		"revision":     raw(rev),
		"verification": raw("bad scope"),
		"review_scope": raw("invalid"),
	}); err == nil {
		t.Fatal("buildMCPRequestReviewBody MUST reject invalid review_scope")
	}

	chkBody, err := buildMCPRunTechOpBody(map[string]json.RawMessage{
		"card":             raw(cardID),
		"expected_version": raw(1),
		"revision":         raw(rev),
		"kind":             raw("candidate_check"),
		"profile":          raw("integration"),
	})
	if err != nil || chkBody["profile"] != "integration" {
		t.Fatalf("buildMCPRunTechOpBody(candidate_check, integration): body=%+v err=%v", chkBody, err)
	}
	for _, tc := range []struct {
		kind    string
		profile string
	}{
		{kind: "candidate_review", profile: "integration"},
		{kind: "candidate_review", profile: ""},
		{kind: "candidate_check", profile: ""},
	} {
		if _, err := buildMCPRunTechOpBody(map[string]json.RawMessage{
			"card":             raw(cardID),
			"expected_version": raw(1),
			"revision":         raw(rev),
			"kind":             raw(tc.kind),
			"profile":          raw(tc.profile),
		}); err == nil {
			t.Fatalf("buildMCPRunTechOpBody MUST reject kind=%s profile=%q", tc.kind, tc.profile)
		}
	}
}

func TestCLITechOpsRunRejectsEmptyOrCandidateReviewProfile(t *testing.T) {
	reqID := uuid.NewV4().String()
	cardID := uuid.NewV4().String()
	rev := "1111111111111111111111111111111111111111"
	for _, tc := range []struct {
		kind    string
		profile string
	}{
		{kind: "candidate_check", profile: ""},
		{kind: "candidate_check", profile: "   "},
		{kind: "candidate_check", profile: " unit "},
		{kind: "candidate_review", profile: ""},
		{kind: "candidate_review", profile: "unit"},
	} {
		var out, errOut bytes.Buffer
		code := runRequestTechOpsRun([]string{
			"--request", reqID,
			"--card", cardID,
			"--expected-version", "1",
			"--revision", rev,
			"--kind", tc.kind,
			"--profile", tc.profile,
		}, &out, &errOut)
		if code != 2 {
			t.Fatalf("CLI tech-ops run kind=%s profile=%q: got exit %d want 2 (stderr=%q)", tc.kind, tc.profile, code, errOut.String())
		}
	}
}
