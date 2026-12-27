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
	if err := env.store.StartRequestResearchPrompt(ctx, w.RequestResearch.OperationID, w.RequestResearch.Claim, rev, "/tmp/repo.git"); err != nil {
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
	if req.PlanApproval == nil || !req.PlanApproval.Required || req.PlanApproval.Status != domain.PlanApprovalPendingProposal {
		t.Fatalf("unexpected created request plan_approval: %+v", req.PlanApproval)
	}
	grantDir := filepath.Join(t.TempDir(), "grants")
	if err := os.Mkdir(grantDir, 0o700); err != nil {
		t.Fatal(err)
	}
	grantCoord := filepath.Join(grantDir, "coord.grant")
	env.runOwner(0, "credential", "--request", req.ID, "--participant", domain.Coordinator, "--output", grantCoord)

	assertCLIPlanApprovalGuards(t, env, req.ID, grantCoord)
	completeCLITestResearch(t, env, proj.ID, rev1, "Plan \x1b[31mred\x1b[0m\nLine 2")

	textOut, _ := env.runOwner(0, "proposals", "--request", req.ID, "--format", "text")
	if strings.Contains(textOut, "\x1b") || !strings.Contains(textOut, "Plan red") || !strings.Contains(textOut, "awaiting_approval") {
		t.Fatalf("unexpected proposals text output: %q", textOut)
	}
	agentJSON, _ := env.runAgent(grantCoord, 0, "proposals", "--format", "json")
	if propList := mustUnmarshalJSON[domain.RequestProposalList](t, agentJSON); propList.RequestID != req.ID || len(propList.Proposals) != 1 {
		t.Fatalf("unexpected participant proposals json: %+v", propList)
	}

	approveOut, _ := env.runOwner(0, "plan-decision", "--request", req.ID, "--expected-version", "1", "--decision", "approve", "--note", "Looks good")
	if approved := mustUnmarshalJSON[domain.RequestPlanDecisionResult](t, approveOut); approved.Request.PlanApproval.Status != domain.PlanApprovalApproved {
		t.Fatalf("unexpected plan-decision approve output: %+v", approved)
	}

	reopenOut, _ := env.runOwner(0, "plan-reapproval", "--request", req.ID, "--note", "Scope expanded")
	if reopened := mustUnmarshalJSON[domain.Request](t, reopenOut); reopened.PlanApproval == nil || reopened.PlanApproval.Status != domain.PlanApprovalPendingProposal {
		t.Fatalf("unexpected plan-reapproval output: %+v", reopened)
	}
	w2, err := env.store.ClaimProjectWork(ctx, proj.ID, store.ProjectWorkClaimOptions{MaxConcurrent: 4})
	if err != nil || w2 == nil || w2.RequestResearch == nil {
		t.Fatalf("expected research claim after reopen, got %+v err=%v", w2, err)
	}
	if err := env.store.FailRequestResearch(ctx, w2.RequestResearch.OperationID, w2.RequestResearch.Claim, domain.BackgroundOperationSetup, domain.BackgroundOperationFailed, "research_profile_missing"); err != nil {
		t.Fatal(err)
	}
	retryOut, _ := env.runOwner(0, "research-retry", "--request", req.ID, "--note", "Configured research profile")
	if retried := mustUnmarshalJSON[domain.Request](t, retryOut); retried.PlanApproval == nil || retried.PlanApproval.Status != domain.PlanApprovalPendingProposal {
		t.Fatalf("unexpected research-retry output: %+v", retried)
	}

	completeCLITestResearch(t, env, proj.ID, rev1, "Proposal v2")
	rejectOut, _ := env.runOwner(0, "plan-decision", "--request", req.ID, "--expected-version", "2", "--decision", "reject", "--note", "Drop task", "--request-id", uuid.NewV4().String())
	if rejected := mustUnmarshalJSON[domain.RequestPlanDecisionResult](t, rejectOut); rejected.Request.State != domain.RequestPlanRejected {
		t.Fatalf("unexpected plan-decision reject output: %+v", rejected)
	}
}
