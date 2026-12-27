package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

func completeCLITestResearch(t *testing.T, env *requestCLIEnv, projID, rev, text string) {
	t.Helper()
	ctx := t.Context()
	w, err := env.store.ClaimProjectWork(ctx, projID, store.ProjectWorkClaimOptions{MaxConcurrent: 4})
	if err != nil || w == nil || w.RequestResearch == nil {
		t.Fatalf("expected research claim, got %+v err=%v", w, err)
	}
	if err := env.store.StartRequestResearchPrompt(ctx, w.RequestResearch.OperationID, w.RequestResearch.Claim, rev, "/tmp/repo.git", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := env.store.CompleteRequestResearch(ctx, w.RequestResearch.OperationID, w.RequestResearch.Claim, rev, "/tmp/repo.git", text); err != nil {
		t.Fatal(err)
	}
}

func assertCLIPlanApprovalGuards(t *testing.T, env *requestCLIEnv, reqID, grantCoord string) {
	t.Helper()
	var helpOut, helpErr bytes.Buffer
	if code := run([]string{"requests", "plan-decision", "--help"}, &helpOut, &helpErr); code != 0 {
		t.Fatalf("plan-decision --help failed: code=%d err=%s", code, helpErr.String())
	}
	assertContainsAll(t, "plan-decision --help", helpOut.String(), "--expected-version", "-decision", "flow-previous-request")

	t.Setenv("ARTEL_REQUEST_CREDENTIAL_FILE", grantCoord)
	for _, cmdArgs := range [][]string{
		{"requests", "plan-decision", "--endpoint", env.endpoint, "--token-file", env.tokenPath, "--request", reqID, "--expected-version", "1", "--decision", "approve"},
		{"requests", "research-retry", "--endpoint", env.endpoint, "--token-file", env.tokenPath, "--request", reqID},
		{"requests", "plan-reapproval", "--endpoint", env.endpoint, "--token-file", env.tokenPath, "--request", reqID, "--note", "Reopen"},
	} {
		var outBuf, errBuf bytes.Buffer
		if code := run(cmdArgs, &outBuf, &errBuf); code != 2 || !strings.Contains(errBuf.String(), "ARTEL_REQUEST_CREDENTIAL_FILE") {
			t.Fatalf("%v should fail exit 2 with ARTEL_REQUEST_CREDENTIAL_FILE set, got code=%d err=%s", cmdArgs, code, errBuf.String())
		}
	}
	t.Setenv("ARTEL_REQUEST_CREDENTIAL_FILE", "")
}

func TestCLIRequestPlanApprovalEndToEnd(t *testing.T) {
	env := newRequestCLIEnv(t)
	ctx := t.Context()
	proj := env.createProject("plan-approval-cli")
	rev1 := strings.Repeat("d", 40)

	createOut, _ := env.runOwner(0, "create", "--project", proj.ID, "--goal", "CLI plan approval test", "--require-plan-approval")
	req := mustUnmarshalJSON[domain.Request](t, createOut)
	// Without an ACP runtime attached to requestCLIEnv, create enters research_blocked immediately
	// and can be rejected cleanly at expected_version=0; test full research flow on a store-queued request too.
	if req.PlanApproval == nil || !req.PlanApproval.Required || req.PlanApproval.Status != domain.PlanApprovalResearchBlocked {
		t.Fatalf("unexpected unconfigured request plan_approval: %+v", req.PlanApproval)
	}
	v0RejectOut, _ := env.runOwner(0, "plan-decision", "--request", req.ID, "--expected-version", "0", "--decision", "reject", "--note", "No research profile yet")
	if v0Rej := mustUnmarshalJSON[domain.RequestPlanDecisionResult](t, v0RejectOut); v0Rej.Request.State != domain.RequestPlanRejected || v0Rej.Proposal != nil {
		t.Fatalf("unexpected version-0 CLI reject output: %+v", v0Rej)
	}
	// proposals --format text must still render rejection details when RejectedVersion == 0.
	v0Text, _ := env.runOwner(0, "proposals", "--request", req.ID, "--format", "text")
	if !strings.Contains(v0Text, "Rejected: at=") || !strings.Contains(v0Text, "No research profile yet") {
		t.Fatalf("expected rejection timestamp and reason for version-0 reject, got %q", v0Text)
	}

	storeCreateRes, err := env.store.MutateRequest(ctx, store.RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), store.RequestInput{
		ProjectID: proj.ID, Goal: "CLI plan approval full cycle", RequirePlanApproval: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	req = mustUnmarshalJSON[domain.Request](t, string(storeCreateRes.Body))
	grantDir := filepath.Join(t.TempDir(), "grants")
	if err := os.Mkdir(grantDir, 0o700); err != nil {
		t.Fatal(err)
	}
	grantCoord := filepath.Join(grantDir, "coord.grant")
	env.runOwner(0, "credential", "--request", req.ID, "--participant", domain.Coordinator, "--output", grantCoord)

	assertCLIPlanApprovalGuards(t, env, req.ID, grantCoord)
	completeCLITestResearch(t, env, proj.ID, rev1, "Plan \x1b[31mred\x1b[0m\nLine 2")

	textOut, _ := env.runOwner(0, "proposals", "--request", req.ID, "--latest", "--format", "text")
	if strings.Contains(textOut, "\x1b") || !strings.Contains(textOut, "Plan red") || !strings.Contains(textOut, "awaiting_approval") {
		t.Fatalf("unexpected proposals text output: %q", textOut)
	}
	agentJSON, _ := env.runAgent(grantCoord, 0, "proposals", "--version", "1", "--format", "json")
	if propList := mustUnmarshalJSON[domain.RequestProposalList](t, agentJSON); propList.RequestID != req.ID || len(propList.Proposals) != 1 {
		t.Fatalf("unexpected participant proposals json: %+v", propList)
	}

	approveOut, _ := env.runOwner(0, "plan-decision", "--request", req.ID, "--expected-version", "1", "--decision", "approve", "--note", "Looks good")
	if approved := mustUnmarshalJSON[domain.RequestPlanDecisionResult](t, approveOut); approved.Request.PlanApproval.Status != domain.PlanApprovalApproved {
		t.Fatalf("unexpected plan-decision approve output: %+v", approved)
	}

	// Without a configured native research runtime, plan-reapproval fails closed with HTTP 409.
	if _, errText := env.runOwner(1, "plan-reapproval", "--request", req.ID, "--note", "Scope expanded"); !strings.Contains(errText, "HTTP 409") {
		t.Fatalf("expected HTTP 409 on plan-reapproval without research runtime, got %s", errText)
	}
	// Reopen via store, complete v2, and reject via CLI.
	if _, err := env.store.ReopenRequestPlanApproval(ctx, req.ID, uuid.NewV4().String(), store.ReopenPlanApprovalInput{Note: "Scope expanded"}); err != nil {
		t.Fatal(err)
	}
	completeCLITestResearch(t, env, proj.ID, rev1, "Proposal v2")
	rejectOut, _ := env.runOwner(0, "plan-decision", "--request", req.ID, "--expected-version", "2", "--decision", "reject", "--note", "Drop task", "--request-id", uuid.NewV4().String())
	if rejected := mustUnmarshalJSON[domain.RequestPlanDecisionResult](t, rejectOut); rejected.Request.State != domain.RequestPlanRejected {
		t.Fatalf("unexpected plan-decision reject output: %+v", rejected)
	}
}
