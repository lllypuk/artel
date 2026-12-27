package api

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/acp"
	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/store"
)

func setupPlanApprovalWorkAPI(t *testing.T, withNativeResearch bool) workAPI {
	t.Helper()
	f, _ := setupFlowAPIFixture(t)
	if !withNativeResearch {
		return f
	}
	resHome := filepath.Join(t.TempDir(), "res-home")
	if err := os.Mkdir(resHome, 0o700); err != nil {
		t.Fatal(err)
	}
	resPolicy := filepath.Join(resHome, "policy.toml")
	if err := os.WriteFile(resPolicy, []byte("# policy\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	coordHome := filepath.Join(t.TempDir(), "coord-home")
	devHome := filepath.Join(t.TempDir(), "dev-home")
	for _, d := range []string{coordHome, devHome} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	cfg := acp.Config{
		Projects: map[string]acp.Project{
			f.project: {
				Coordinator: acp.Profile{Command: []string{"/bin/true"}, Home: coordHome, Model: "m"},
				Developer:   acp.Profile{Command: []string{"/bin/true"}, Home: devHome, Model: "m"},
				Research: &acp.ResearchConfig{
					Mode:           acp.ResearchNative,
					TrustedAdapter: true,
					Profile:        &acp.Profile{Command: []string{"/bin/true"}, Home: resHome, Model: "m"},
					SandboxOption:  &acp.Option{ID: "mode", Value: "native-safe"},
					PolicyFile:     resPolicy,
				},
			},
		},
	}
	instance, err := f.store.RequestInstance(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	rt, err := app.NewACPRuntime(t.Context(), f.store, local.Paths{DataDir: f.store.DataDir()}, instance, true, cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	f.handler = protectWorkFixture(t, f.store, f.owner.Token, "127.0.0.1:7331", New(t.Context(), f.store, WithACPRuntime(rt)))
	return f
}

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

func assertHTTPPlanApprovalAuth(t *testing.T, f *workAPI, reqID, otherReqID string, grantCoord, grantOther app.RequestCredential) {
	t.Helper()
	propList := workDecode[domain.RequestProposalList](t, f.call(f.owner, "GET", "/acp/v1/requests/"+reqID+"/proposals", "", nil, 200))
	if propList.RequestID != reqID || propList.PlanApproval == nil || len(propList.Proposals) != 0 {
		t.Fatalf("unexpected initial proposal list: %+v", propList)
	}
	// Ungated request returns plan_approval: null matching OpenAPI schema.
	ungatedList := workDecode[domain.RequestProposalList](t, f.call(f.owner, "GET", "/acp/v1/requests/"+otherReqID+"/proposals", "", nil, 200))
	if ungatedList.PlanApproval != nil || len(ungatedList.Proposals) != 0 {
		t.Fatalf("expected null plan_approval on ungated request, got %+v", ungatedList)
	}
	f.call(grantCoord, "GET", "/acp/v1/requests/"+reqID+"/proposals", "", nil, 200)
	f.call(grantOther, "GET", "/acp/v1/requests/"+reqID+"/proposals", "", nil, 401)
	f.call(f.owner, "GET", "/acp/v1/requests/"+reqID+"/proposals?limit=5", "", nil, 400)
	f.call(f.owner, "GET", "/acp/v1/requests/"+reqID+"/proposals?version=1&latest=true", "", nil, 400)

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
	if err := f.store.StartRequestResearchPrompt(ctx, op.OperationID, op.Claim, rev, "/tmp/repo.git", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.CompleteRequestResearch(ctx, op.OperationID, op.Claim, rev, "/tmp/repo.git", text); err != nil {
		t.Fatal(err)
	}
}

func assertHTTPPlanEventsEmitted(t *testing.T, f *workAPI, reqID string) {
	t.Helper()
	page := workDecode[struct {
		Events []domain.RequestEvent `json:"events"`
	}](t, f.call(f.owner, "GET", "/acp/v1/events?request_id="+reqID, "", nil, 200))
	seen := map[string]int{}
	var readyVersions []int64
	for _, ev := range page.Events {
		seen[ev.Kind]++
		if ev.Kind == domain.RequestEventPlanProposalReady {
			readyVersions = append(readyVersions, ev.ProposalVersion)
		}
	}
	if len(readyVersions) != 2 || readyVersions[0] != 1 || readyVersions[1] != 2 ||
		seen[domain.RequestEventPlanRevisionRequested] < 2 ||
		seen[domain.RequestEventPlanResearchBlocked] < 1 ||
		seen[domain.RequestEventPlanApproved] < 1 {
		t.Fatalf("missing expected plan lifecycle events: seen=%+v readyVersions=%v", seen, readyVersions)
	}
}

func TestHTTPRequestPlanApprovalContractAndAuth(t *testing.T) {
	f := setupPlanApprovalWorkAPI(t, true)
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

	assertHTTPPlanApprovalAuth(t, &f, req.ID, otherReq.ID, grantCoord, grantOther)
	completeHTTPTestResearch(t, &f, req.ID, rev1, "Proposal v1")

	f.call(f.owner, "POST", "/acp/v1/requests/"+req.ID+"/plan-decision", uuid.NewV4().String(), map[string]any{
		"expected_version": 1, "decision": "approve", "extra": true,
	}, 400)
	f.call(f.owner, "POST", "/acp/v1/requests/"+req.ID+"/plan-decision", uuid.NewV4().String(), map[string]any{
		"expected_version": 1, "decision": "revise", "note": "",
	}, 400)
	reviseOut := workDecode[domain.RequestPlanDecisionResult](t, f.call(f.owner, "POST", "/acp/v1/requests/"+req.ID+"/plan-decision", uuid.NewV4().String(), map[string]any{
		"expected_version": 1, "decision": "revise", "note": "Need error cases",
	}, 200))
	if reviseOut.Request.PlanApproval.Status != domain.PlanApprovalPendingProposal || reviseOut.Proposal == nil || reviseOut.Proposal.Decision != domain.PlanDecisionRevise {
		t.Fatalf("unexpected revise response: %+v", reviseOut)
	}

	op2 := claimHTTPTestResearch(t, &f, req.ID)
	if err := f.store.FailRequestResearch(ctx, op2.OperationID, op2.Claim, domain.BackgroundOperationSetup, domain.BackgroundOperationFailed, "research_profile_missing"); err != nil {
		t.Fatal(err)
	}
	assertHTTPBlockedResearchRetryFencing(t, &f, req.ID)
	completeHTTPTestResearch(t, &f, req.ID, rev2, "Proposal v2")

	// Verify bounded single-proposal queries (?latest=true and ?version=1).
	latest := workDecode[domain.RequestProposalList](t, f.call(f.owner, "GET", "/acp/v1/requests/"+req.ID+"/proposals?latest=true", "", nil, 200))
	if len(latest.Proposals) != 1 || latest.Proposals[0].Version != 2 {
		t.Fatalf("unexpected latest proposal query: %+v", latest)
	}
	v1Only := workDecode[domain.RequestProposalList](t, f.call(f.owner, "GET", "/acp/v1/requests/"+req.ID+"/proposals?version=1", "", nil, 200))
	if len(v1Only.Proposals) != 1 || v1Only.Proposals[0].Version != 1 {
		t.Fatalf("unexpected v1 proposal query: %+v", v1Only)
	}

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
	assertHTTPRejectBlockedAfterV1(t, &f, rev1)
	assertHTTPPlanEventsEmitted(t, &f, req.ID)
}

func assertHTTPBlockedResearchRetryFencing(t *testing.T, f *workAPI, reqID string) {
	t.Helper()
	blockedReq := workDecode[domain.Request](t, f.call(f.owner, "GET", "/acp/v1/requests/"+reqID, "", nil, 200))
	if blockedReq.PlanApproval == nil || blockedReq.PlanApproval.BlockID == "" {
		t.Fatalf("expected non-empty block_id on research_blocked: %+v", blockedReq.PlanApproval)
	}
	f.call(f.owner, "POST", "/acp/v1/requests/"+reqID+"/research-retry", uuid.NewV4().String(), map[string]any{
		"expected_version": 1, "expected_block_id": "",
	}, 400)
	f.call(f.owner, "POST", "/acp/v1/requests/"+reqID+"/research-retry", uuid.NewV4().String(), map[string]any{
		"expected_version": 1, "expected_block_id": uuid.NewV4().String(),
	}, 409)
	stillBlocked := workDecode[domain.Request](t, f.call(f.owner, "GET", "/acp/v1/requests/"+reqID, "", nil, 200))
	if stillBlocked.PlanApproval.Status != domain.PlanApprovalResearchBlocked || stillBlocked.PlanApproval.BlockID != blockedReq.PlanApproval.BlockID {
		t.Fatalf("stale expected_block_id mutated request state: %+v", stillBlocked.PlanApproval)
	}
	retried := workDecode[domain.Request](t, f.call(f.owner, "POST", "/acp/v1/requests/"+reqID+"/research-retry", uuid.NewV4().String(), map[string]any{
		"expected_version": 1, "expected_block_id": blockedReq.PlanApproval.BlockID,
	}, 200))
	if retried.PlanApproval == nil || retried.PlanApproval.Status != domain.PlanApprovalPendingProposal {
		t.Fatalf("unexpected research-retry response: %+v", retried)
	}
}

func assertHTTPRejectBlockedAfterV1(t *testing.T, f *workAPI, rev1 string) {
	t.Helper()
	ctx := t.Context()
	reqBlockedV2 := workDecode[domain.Request](t, f.call(f.owner, "POST", "/acp/v1/requests", uuid.NewV4().String(), map[string]any{
		"project_id": f.project, "goal": "Reject blocked v2", "require_plan_approval": true,
	}, 200))
	completeHTTPTestResearch(t, f, reqBlockedV2.ID, rev1, "V1 before blocked v2")
	f.call(f.owner, "POST", "/acp/v1/requests/"+reqBlockedV2.ID+"/plan-decision", uuid.NewV4().String(), map[string]any{
		"expected_version": 1, "decision": "revise", "note": "Revise to v2",
	}, 200)
	opBlocked := claimHTTPTestResearch(t, f, reqBlockedV2.ID)
	if err := f.store.FailRequestResearch(ctx, opBlocked.OperationID, opBlocked.Claim, domain.BackgroundOperationSetup, domain.BackgroundOperationFailed, "research_policy_invalid"); err != nil {
		t.Fatal(err)
	}
	blockedV2 := workDecode[domain.Request](t, f.call(f.owner, "GET", "/acp/v1/requests/"+reqBlockedV2.ID, "", nil, 200))
	if blockedV2.PlanApproval == nil || blockedV2.PlanApproval.BlockID == "" {
		t.Fatalf("expected non-empty block_id on blocked v2: %+v", blockedV2.PlanApproval)
	}
	// Validation: empty/invalid expected_status or conflicting combinations return 400.
	f.call(f.owner, "POST", "/acp/v1/requests/"+reqBlockedV2.ID+"/plan-decision", uuid.NewV4().String(), map[string]any{
		"expected_version": 1, "decision": "reject", "note": "Empty status", "expected_status": "",
	}, 400)
	f.call(f.owner, "POST", "/acp/v1/requests/"+reqBlockedV2.ID+"/plan-decision", uuid.NewV4().String(), map[string]any{
		"expected_version": 1, "decision": "reject", "note": "Block on awaiting", "expected_status": domain.PlanApprovalAwaitingApproval, "expected_block_id": blockedV2.PlanApproval.BlockID,
	}, 400)
	f.call(f.owner, "POST", "/acp/v1/requests/"+reqBlockedV2.ID+"/plan-decision", uuid.NewV4().String(), map[string]any{
		"expected_version": 1, "decision": "approve", "expected_status": domain.PlanApprovalResearchBlocked,
	}, 400)
	// Stale reject prepared while v1 was awaiting_approval must fail with 409
	// once v1 was revised and follow-up research entered research_blocked (still v1).
	f.call(f.owner, "POST", "/acp/v1/requests/"+reqBlockedV2.ID+"/plan-decision", uuid.NewV4().String(), map[string]any{
		"expected_version": 1, "decision": "reject", "note": "Stale awaiting reject", "expected_status": domain.PlanApprovalAwaitingApproval,
	}, 409)
	stillBlockedV2 := workDecode[domain.Request](t, f.call(f.owner, "GET", "/acp/v1/requests/"+reqBlockedV2.ID, "", nil, 200))
	if stillBlockedV2.State != "todo" || stillBlockedV2.PlanApproval == nil || stillBlockedV2.PlanApproval.Status != domain.PlanApprovalResearchBlocked {
		t.Fatalf("stale awaiting_approval reject mutated blocked request: %+v", stillBlockedV2)
	}
	// Stale expected_block_id on blocked-plan rejection must fail with 409 without rejecting.
	f.call(f.owner, "POST", "/acp/v1/requests/"+reqBlockedV2.ID+"/plan-decision", uuid.NewV4().String(), map[string]any{
		"expected_version": 1, "decision": "reject", "note": "Stale reject", "expected_status": domain.PlanApprovalResearchBlocked, "expected_block_id": uuid.NewV4().String(),
	}, 409)
	rejKey := uuid.NewV4().String()
	rejPayload := map[string]any{
		"expected_version": 1, "decision": "reject", "note": "Abandon blocked v2",
		"expected_status": domain.PlanApprovalResearchBlocked, "expected_block_id": blockedV2.PlanApproval.BlockID,
	}
	rejBlocked := workDecode[domain.RequestPlanDecisionResult](t, f.call(f.owner, "POST", "/acp/v1/requests/"+reqBlockedV2.ID+"/plan-decision", rejKey, rejPayload, 200))
	if rejBlocked.Request.State != domain.RequestPlanRejected || rejBlocked.Proposal != nil {
		t.Fatalf("unexpected blocked-after-v1 reject result: %+v", rejBlocked)
	}
	// Idempotent replay with the same key and expected_status still returns 200 after transition.
	rejReplay := workDecode[domain.RequestPlanDecisionResult](t, f.call(f.owner, "POST", "/acp/v1/requests/"+reqBlockedV2.ID+"/plan-decision", rejKey, rejPayload, 200))
	if rejReplay.Request.State != domain.RequestPlanRejected {
		t.Fatalf("unexpected replay result: %+v", rejReplay)
	}
	// Verify v1's prior revise decision and note remain intact after rejecting blocked v2.
	v1After := workDecode[domain.RequestProposalList](t, f.call(f.owner, "GET", "/acp/v1/requests/"+reqBlockedV2.ID+"/proposals?version=1", "", nil, 200))
	if len(v1After.Proposals) != 1 || v1After.Proposals[0].Decision != domain.PlanDecisionRevise || v1After.Proposals[0].DecisionNote != "Revise to v2" {
		t.Fatalf("blocked-v2 reject overwrote v1 proposal: %+v", v1After)
	}
}

func TestHTTPRequestPlanApprovalWithoutResearchWorkerFailsClosedAndRejectsAtVersionZero(t *testing.T) {
	f := setupPlanApprovalWorkAPI(t, false)
	req := workDecode[domain.Request](t, f.call(f.owner, "POST", "/acp/v1/requests", uuid.NewV4().String(), map[string]any{
		"project_id": f.project, "goal": "No research worker configured", "require_plan_approval": true,
	}, 200))
	if req.PlanApproval == nil || req.PlanApproval.Status != domain.PlanApprovalResearchBlocked || req.PlanApproval.BlockReasonCode != "research_profile_missing" {
		t.Fatalf("expected immediate research_blocked(research_profile_missing) without worker, got %+v", req.PlanApproval)
	}
	// research-retry fails closed with 409 while no research profile is configured.
	f.call(f.owner, "POST", "/acp/v1/requests/"+req.ID+"/research-retry", uuid.NewV4().String(), map[string]any{}, 409)
	// Owner can cleanly reject the research_blocked request at expected_version=0 so it never wedges the project.
	rejected := workDecode[domain.RequestPlanDecisionResult](t, f.call(f.owner, "POST", "/acp/v1/requests/"+req.ID+"/plan-decision", uuid.NewV4().String(), map[string]any{
		"expected_version": 0, "decision": "reject", "note": "Configure research profile later",
	}, 200))
	if rejected.Request.State != domain.RequestPlanRejected || rejected.Proposal != nil {
		t.Fatalf("unexpected version-0 reject result: %+v", rejected)
	}
}
