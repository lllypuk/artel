package api

import (
	"strings"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

func claimHTTPTestResearch(t *testing.T, f *workAPI, reqID string) *store.ClaimedRequestResearch {
	t.Helper()
	ctx := t.Context()
	for range 8 {
		w, err := f.store.ClaimProjectWork(ctx, f.project, store.ProjectWorkClaimOptions{MaxConcurrent: 4})
		if err != nil {
			t.Fatal(err)
		}
		if w == nil {
			t.Fatal("expected claimable research work, got nil")
		}
		if w.RequestResearch != nil && w.RequestResearch.RequestID == reqID {
			return w.RequestResearch
		}
		if w.Assignment != nil {
			if err := f.store.FinishACP(ctx, w.Assignment, ""); err != nil {
				t.Fatal(err)
			}
		}
	}
	t.Fatal("did not claim research work")
	return nil
}

func assertHTTPPlanApprovalAuth(t *testing.T, f *workAPI, reqID string, grantCoord, grantOther app.RequestCredential) {
	t.Helper()
	propList := workDecode[domain.RequestProposalList](t, f.call(f.owner, "GET", "/acp/v1/requests/"+reqID+"/proposals", "", nil, 200))
	if propList.RequestID != reqID || propList.PlanApproval == nil || len(propList.Proposals) != 0 {
		t.Fatalf("unexpected initial proposal list: %+v", propList)
	}
	f.call(grantCoord, "GET", "/acp/v1/requests/"+reqID+"/proposals", "", nil, 200)
	f.call(grantOther, "GET", "/acp/v1/requests/"+reqID+"/proposals", "", nil, 401)
	f.call(f.owner, "GET", "/acp/v1/requests/"+reqID+"/proposals?limit=5", "", nil, 400)

	f.call(grantCoord, "POST", "/acp/v1/requests/"+reqID+"/plan-decision", uuid.NewV4().String(), map[string]any{
		"expected_version": 1, "decision": "approve",
	}, 401)
	f.call(grantCoord, "POST", "/acp/v1/requests/"+reqID+"/research-retry", uuid.NewV4().String(), map[string]any{}, 401)
	f.call(grantCoord, "POST", "/acp/v1/requests/"+reqID+"/plan-reapproval", uuid.NewV4().String(), map[string]any{
		"note": "Reopen",
	}, 401)
}

func completeHTTPTestResearch(t *testing.T, f *workAPI, reqID, rev, text string) {
	t.Helper()
	ctx := t.Context()
	op := claimHTTPTestResearch(t, f, reqID)
	if err := f.store.StartRequestResearchPrompt(ctx, op.OperationID, op.Claim, rev, "/tmp/repo.git"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.CompleteRequestResearch(ctx, op.OperationID, op.Claim, rev, "/tmp/repo.git", text); err != nil {
		t.Fatal(err)
	}
}

func TestHTTPRequestPlanApprovalContractAndAuth(t *testing.T) {
	f, _ := setupFlowAPIFixture(t)
	ctx := t.Context()
	rev1 := strings.Repeat("1", 40)
	rev2 := strings.Repeat("2", 40)

	req := workDecode[domain.Request](t, f.call(f.owner, "POST", "/acp/v1/requests", uuid.NewV4().String(), map[string]any{
		"project_id": f.project, "goal": "Plan approval HTTP contract", "require_plan_approval": true,
	}, 200))
	if req.PlanApproval == nil || !req.PlanApproval.Required || req.PlanApproval.Status != domain.PlanApprovalPendingProposal {
		t.Fatalf("unexpected plan_approval on create: %+v", req.PlanApproval)
	}

	grantCoord := workDecode[app.RequestCredential](t, f.call(f.owner, "GET", "/acp/v1/requests/"+req.ID+"/credentials/coordinator", "", nil, 200))
	otherReq := workDecode[domain.Request](t, f.call(f.owner, "POST", "/acp/v1/requests", uuid.NewV4().String(), map[string]any{
		"project_id": f.project, "goal": "Other request",
	}, 200))
	grantOther := workDecode[app.RequestCredential](t, f.call(f.owner, "GET", "/acp/v1/requests/"+otherReq.ID+"/credentials/coordinator", "", nil, 200))

	assertHTTPPlanApprovalAuth(t, &f, req.ID, grantCoord, grantOther)
	completeHTTPTestResearch(t, &f, req.ID, rev1, "Proposal v1")

	// Validation 400 + revise 200.
	f.call(f.owner, "POST", "/acp/v1/requests/"+req.ID+"/plan-decision", uuid.NewV4().String(), map[string]any{
		"expected_version": 1, "decision": "approve", "extra": true,
	}, 400)
	f.call(f.owner, "POST", "/acp/v1/requests/"+req.ID+"/plan-decision", uuid.NewV4().String(), map[string]any{
		"expected_version": 1, "decision": "revise", "note": "",
	}, 400)
	reviseOut := workDecode[domain.RequestPlanDecisionResult](t, f.call(f.owner, "POST", "/acp/v1/requests/"+req.ID+"/plan-decision", uuid.NewV4().String(), map[string]any{
		"expected_version": 1, "decision": "revise", "note": "Need error cases",
	}, 200))
	if reviseOut.Request.PlanApproval.Status != domain.PlanApprovalPendingProposal || reviseOut.Proposal.Decision != domain.PlanDecisionRevise {
		t.Fatalf("unexpected revise response: %+v", reviseOut)
	}

	// Simulate blocked research -> research-retry `{}` -> complete v2 -> approve -> plan-reapproval.
	op2 := claimHTTPTestResearch(t, &f, req.ID)
	if err := f.store.FailRequestResearch(ctx, op2.OperationID, op2.Claim, domain.BackgroundOperationSetup, domain.BackgroundOperationFailed, "research_profile_missing"); err != nil {
		t.Fatal(err)
	}
	retried := workDecode[domain.Request](t, f.call(f.owner, "POST", "/acp/v1/requests/"+req.ID+"/research-retry", uuid.NewV4().String(), map[string]any{}, 200))
	if retried.PlanApproval == nil || retried.PlanApproval.Status != domain.PlanApprovalPendingProposal {
		t.Fatalf("unexpected research-retry response: %+v", retried)
	}
	completeHTTPTestResearch(t, &f, req.ID, rev2, "Proposal v2")
	approved := workDecode[domain.RequestPlanDecisionResult](t, f.call(f.owner, "POST", "/acp/v1/requests/"+req.ID+"/plan-decision", uuid.NewV4().String(), map[string]any{
		"expected_version": 2, "decision": "approve",
	}, 200))
	if approved.Request.PlanApproval.Status != domain.PlanApprovalApproved || approved.Request.PlanApproval.ApprovedVersion != 2 {
		t.Fatalf("unexpected approve response: %+v", approved)
	}

	f.call(f.owner, "POST", "/acp/v1/requests/"+req.ID+"/plan-reapproval", uuid.NewV4().String(), map[string]any{"note": "   "}, 400)
	reopened := workDecode[domain.Request](t, f.call(f.owner, "POST", "/acp/v1/requests/"+req.ID+"/plan-reapproval", uuid.NewV4().String(), map[string]any{"note": "Goal changed"}, 200))
	if reopened.PlanApproval == nil || reopened.PlanApproval.Status != domain.PlanApprovalPendingProposal {
		t.Fatalf("unexpected plan-reapproval response: %+v", reopened)
	}
	f.call(f.owner, "GET", "/acp/v1/events?request_id="+req.ID, "", nil, 200)
}
