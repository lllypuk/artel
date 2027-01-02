package api

import (
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/acp"
	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/store"
)

func commitAPIWorktreeFile(t *testing.T, dir, name, body, msg string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, dir, "add", name)
	runGitTest(t, dir, "-c", "user.name=Dev", "-c", "user.email=dev@example.invalid", "commit", "-qm", msg)
	return runGitTest(t, dir, "rev-parse", "HEAD")
}

func seedRepeatStoppedCardReviewForAPIContract(t *testing.T, f *workAPI, projID, reqID string, card domain.RequestCard, coord app.RequestCredential) (domain.CardReview, domain.CardReviewBudget) {
	t.Helper()
	ctx := t.Context()
	dev := workDecode[app.RequestCredential](t, f.call(f.owner, http.MethodGet, "/acp/v1/requests/"+reqID+"/credentials/"+card.ID, "", nil, http.StatusOK))
	card = workDecode[domain.RequestCard](t, f.call(dev, http.MethodPost, "/acp/v1/requests/"+reqID+"/cards/"+card.ID+"/transition", uuid.NewV4().String(), map[string]any{
		"state": "development", "expected_version": card.Version,
	}, http.StatusOK))
	cardWS, found, err := f.store.CardWorkspace(ctx, card.ID)
	if err != nil || !found {
		t.Fatalf("CardWorkspace missing: found=%v err=%v", found, err)
	}
	sha1 := commitAPIWorktreeFile(t, cardWS.WorktreePath, "a.txt", "v1\n", "v1")
	card = workDecode[domain.RequestCard](t, f.call(dev, http.MethodPost, "/acp/v1/requests/"+reqID+"/cards/"+card.ID+"/transition", uuid.NewV4().String(), map[string]any{
		"state": "review", "expected_version": card.Version, "revision": sha1, "evidence": "v1",
	}, http.StatusOK))
	f.call(coord, http.MethodPost, "/acp/v1/requests/"+reqID+"/cards/"+card.ID+"/reviews", uuid.NewV4().String(), map[string]any{
		"revision": sha1, "verification": "v1",
	}, http.StatusOK)
	w1, err := f.store.ClaimProjectWork(ctx, projID, store.ProjectWorkClaimOptions{MaxConcurrent: 2, ReviewMaxRounds: 5})
	if err != nil || w1 == nil || w1.Review == nil || w1.Review.CardID != card.ID {
		t.Fatalf("claim r1: %+v err=%v", w1, err)
	}
	exitOne := 1
	const groundedAPIBody = "Criterion: tenant_authz_enforced\nMechanism: pre_write_tenant_guard\nEffect: cross_tenant_write_allowed\nControl: reject foreign tenant write\nCounterexample: tenant B wrote tenant A\n"
	if _, err := f.store.FinishCardReview(ctx, w1.Review, store.ReviewFinish{
		State: domain.RequestReviewFailed, ExitCode: &exitOne, GatePassed: false, GatingCount: 1,
		Findings: []domain.RequestReviewFinding{{ID: "f1", File: "a.txt", Line: 1, Severity: "major", Title: "Missing tenant authz guard", Body: groundedAPIBody}},
		Diagnostic: &domain.RequestReviewDiagnostic{
			Category: domain.RequestReviewDiagnosticCodeFindings, Stage: "gate", ReasonCode: "gating_findings", NextStep: "rework_and_new_revision",
		},
	}, 5); err != nil {
		t.Fatalf("finish r1: %v", err)
	}
	card = workDecode[domain.RequestCard](t, f.call(coord, http.MethodPost, "/acp/v1/requests/"+reqID+"/cards/"+card.ID+"/transition", uuid.NewV4().String(), map[string]any{
		"state": "review", "expected_version": card.Version, "review_action": "rework", "reason": "fix f1",
		"cause_link": map[string]any{
			"prior_review_id":  w1.Review.Review.ID,
			"prior_finding_id": "f1",
			"criterion":        "tenant_authz_enforced",
			"mechanism":        "pre_write_tenant_guard",
			"effect":           "cross_tenant_write_allowed",
		},
	}, http.StatusOK))
	sha2 := commitAPIWorktreeFile(t, cardWS.WorktreePath, "a.txt", "v2\n", "v2")
	f.call(dev, http.MethodPost, "/acp/v1/requests/"+reqID+"/cards/"+card.ID+"/transition", uuid.NewV4().String(), map[string]any{
		"state": "review", "expected_version": card.Version, "review_action": "resubmit", "revision": sha2, "evidence": "v2",
	}, http.StatusOK)
	f.call(coord, http.MethodPost, "/acp/v1/requests/"+reqID+"/cards/"+card.ID+"/reviews", uuid.NewV4().String(), map[string]any{
		"revision": sha2, "verification": "v2",
	}, http.StatusOK)
	w2, err := f.store.ClaimProjectWork(ctx, projID, store.ProjectWorkClaimOptions{MaxConcurrent: 2, ReviewMaxRounds: 5})
	if err != nil || w2 == nil || w2.Review == nil || w2.Review.CardID != card.ID {
		t.Fatalf("claim r2: %+v err=%v", w2, err)
	}
	rv2, err := f.store.FinishCardReview(ctx, w2.Review, store.ReviewFinish{
		State: domain.RequestReviewFailed, ExitCode: &exitOne, GatePassed: false, GatingCount: 2,
		Findings: []domain.RequestReviewFinding{
			{ID: "f2a", File: "b.txt", Line: 2, Severity: "major", Title: "Reworded tenant guard bypass", Body: groundedAPIBody},
			{ID: "f2b", File: "c.txt", Line: 9, Severity: "major", Title: "Duplicate write path allows foreign tenant", Body: groundedAPIBody},
		},
		Diagnostic: &domain.RequestReviewDiagnostic{
			Category: domain.RequestReviewDiagnosticCodeFindings, Stage: "gate", ReasonCode: "gating_findings", NextStep: "rework_and_new_revision",
		},
	}, 5)
	if err != nil {
		t.Fatalf("finish r2: %v", err)
	}
	budget := workDecode[domain.CardReviewBudget](t, f.call(f.owner, http.MethodGet, "/acp/v1/requests/"+reqID+"/cards/"+card.ID+"/reviews/budget", "", nil, http.StatusOK))
	return rv2, budget
}

func setupMVPContractAPIFixture(t *testing.T) (*workAPI, domain.Project) {
	t.Helper()
	ctx := t.Context()
	dataDir := filepath.Join(t.TempDir(), "data")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	f := &workAPI{
		t:                  t,
		path:               filepath.Join(dataDir, "artel.sqlite"),
		owner:              app.RequestCredential{Token: "test-owner"},
		useDefaultProtocol: true,
	}
	f.reopen()
	t.Cleanup(func() { _ = f.store.Close() })

	repoDir := filepath.Join(t.TempDir(), "repo")
	if err := os.Mkdir(repoDir, 0o700); err != nil {
		t.Fatal(err)
	}
	initGitRepo(t, repoDir)

	proj := workDecode[domain.Project](t, f.call(f.owner, http.MethodPost, "/v1/projects", uuid.NewV4().String(), map[string]any{
		"name":        "api-mvp-proj",
		"root_path":   repoDir,
		"review_mode": "revmux",
	}, http.StatusCreated))
	inst, err := f.store.RequestInstance(ctx)
	if err != nil {
		t.Fatal(err)
	}
	profHome := filepath.Join(t.TempDir(), "home")
	if err := os.Mkdir(profHome, 0o700); err != nil {
		t.Fatal(err)
	}
	prof := acp.Profile{Command: []string{"/bin/true"}, Home: profHome, Model: "m"}
	rt, err := app.NewACPRuntime(ctx, f.store, local.Paths{DataDir: dataDir}, inst, true, acp.Config{
		Artelctl: "/bin/true",
		Profiles: map[string]acp.Profile{"p": prof},
		Projects: map[string]acp.Project{
			proj.ID: {
				Coordinator: prof,
				Developer:   prof,
				Review:      &acp.ReviewConfig{Binary: "/bin/true", ConfigDir: profHome, Home: profHome, TimeoutSeconds: 30, MaxRounds: 5},
			},
		},
	}, nil)
	if err != nil {
		t.Fatalf("NewACPRuntime: %v", err)
	}
	ws := app.NewRequestWorkspacesWithRuntime(f.store, dataDir, rt)
	f.handler = protectWorkFixture(t, f.store, f.owner.Token, "127.0.0.1:7331", New(ctx, f.store, WithRequestWorkspaces(ws), WithACPRuntime(rt)))
	return f, proj
}

// Observable failure: creating a task_result_v1 request with explicit
// review_policy=mvp, adding a card with manual_fallback + exclusions, reading a
// repeat-stopped CardReview (with reason_code=repeat_cause_stopped and
// next_step=owner_review_repeat_stop), and clearing the stop must conform to
// the OpenAPI 3.0.3 schema and enforce owner-only authorization + post-clear
// budget actions.
func TestAPIRepeatStopClearAndReviewPolicyHTTPContract(t *testing.T) {
	f, proj := setupMVPContractAPIFixture(t)

	// Explicit empty review_policy must fail with HTTP 400 per OpenAPI enum.
	f.call(f.owner, http.MethodPost, "/acp/v1/requests", uuid.NewV4().String(), map[string]any{
		"project_id":    proj.ID,
		"goal":          "Empty policy rejected",
		"review_policy": "",
	}, http.StatusBadRequest)

	created := workDecode[domain.Request](t, f.call(f.owner, http.MethodPost, "/acp/v1/requests", uuid.NewV4().String(), map[string]any{
		"project_id":    proj.ID,
		"goal":          "HTTP contract test for explicit MVP policy",
		"review_policy": domain.RequestReviewPolicyMVP,
	}, http.StatusOK))
	if created.ReviewPolicy != domain.RequestReviewPolicyMVP || created.ProtocolVersion != domain.RequestProtocolTaskResult {
		t.Fatalf("unexpected request response: %+v", created)
	}

	coord := workDecode[app.RequestCredential](t, f.call(f.owner, http.MethodGet, "/acp/v1/requests/"+created.ID+"/credentials/coordinator", "", nil, http.StatusOK))
	f.call(coord, http.MethodPost, "/acp/v1/requests/"+created.ID+"/start", uuid.NewV4().String(), map[string]any{}, http.StatusOK)

	card := workDecode[domain.RequestCard](t, f.call(coord, http.MethodPost, "/acp/v1/requests/"+created.ID+"/cards", uuid.NewV4().String(), map[string]any{
		"title": "API Task A",
		"spec": map[string]any{
			"expected_result":     "Result A",
			"acceptance_criteria": "Criteria A",
			"verification_method": "go test ./...",
			"manual_fallback":     "Refuse cleanly before write",
			"exclusions":          "No UI changes",
		},
	}, http.StatusOK))
	if card.Spec == nil || card.Spec.ManualFallback != "Refuse cleanly before write" || card.Spec.Exclusions != "No UI changes" {
		t.Fatalf("TaskSpec manual_fallback/exclusions not round-tripped: %+v", card.Spec)
	}

	clearPath := "/acp/v1/requests/" + created.ID + "/cards/" + card.ID + "/reviews/repeat-stop/clear"
	// Omitting or sending empty expected_block_event_id must fail with HTTP 400.
	f.call(f.owner, http.MethodPost, clearPath, uuid.NewV4().String(), map[string]any{
		"expected_stop_id":        uuid.NewV4().String(),
		"expected_review_id":      uuid.NewV4().String(),
		"expected_result_version": 1,
		"reason":                  "missing block event id",
	}, http.StatusBadRequest)
	f.call(f.owner, http.MethodPost, clearPath, uuid.NewV4().String(), map[string]any{
		"expected_stop_id":        uuid.NewV4().String(),
		"expected_review_id":      uuid.NewV4().String(),
		"expected_result_version": 1,
		"expected_block_event_id": "",
		"reason":                  "empty block event id",
	}, http.StatusBadRequest)
	bogusPayload := map[string]any{
		"expected_stop_id":        uuid.NewV4().String(),
		"expected_review_id":      uuid.NewV4().String(),
		"expected_result_version": 1,
		"expected_block_event_id": uuid.NewV4().String(),
		"strategy":                domain.RepeatClearStrategyReworkNewApproach,
		"reason":                  "test clear",
	}
	f.call(coord, http.MethodPost, clearPath, uuid.NewV4().String(), bogusPayload, http.StatusForbidden)
	conflictBody := f.call(f.owner, http.MethodPost, clearPath, uuid.NewV4().String(), bogusPayload, http.StatusConflict)
	if !strings.Contains(string(conflictBody), "no active card review repeat stop") {
		t.Fatalf("unexpected 409 body: %s", string(conflictBody))
	}

	// Real repeat-stopped CardReview must pass OpenAPI response validation on GET reviews, GET budget, and POST clear.
	rv2, budget := seedRepeatStoppedCardReviewForAPIContract(t, f, proj.ID, created.ID, card, coord)
	if rv2.Diagnostic == nil || rv2.Diagnostic.ReasonCode != "repeat_cause_stopped" || rv2.Diagnostic.NextStep != "owner_review_repeat_stop" {
		t.Fatalf("unexpected stopped review diagnostic: %+v", rv2.Diagnostic)
	}
	if budget.RepeatStop == nil || budget.RepeatStop.PriorHeadRevision == "" || budget.RepeatStop.RemainingRoundsAtStop != 3 || !budget.RepeatStop.BudgetRemainingAtStop {
		t.Fatalf("expected active enriched RepeatStop in budget: %+v", budget)
	}
	// GET card reviews validates repeat_cause_stopped + owner_review_repeat_stop + cause_groups + contract_boundary against OpenAPI 3.0.3!
	f.call(f.owner, http.MethodGet, "/acp/v1/requests/"+created.ID+"/cards/"+card.ID+"/reviews", "", nil, http.StatusOK)

	// Missing strategy on new clear must fail with HTTP 400.
	f.call(f.owner, http.MethodPost, clearPath, uuid.NewV4().String(), map[string]any{
		"expected_stop_id":        budget.RepeatStop.StopID,
		"expected_review_id":      rv2.ID,
		"expected_result_version": 2,
		"expected_block_event_id": budget.RepeatStop.BlockEventID,
		"reason":                  "missing strategy",
	}, http.StatusBadRequest)

	clearRes := workDecode[domain.CardReviewRepeatClearResult](t, f.call(f.owner, http.MethodPost, clearPath, uuid.NewV4().String(), map[string]any{
		"expected_stop_id":        budget.RepeatStop.StopID,
		"expected_review_id":      rv2.ID,
		"expected_result_version": 2,
		"expected_block_event_id": budget.RepeatStop.BlockEventID,
		"strategy":                domain.RepeatClearStrategyNarrowToManualFallback,
		"reason":                  "Owner narrowed automation strictly to declared manual_fallback via HTTP API",
	}, http.StatusOK))
	if !clearRes.Cleared || clearRes.Stop.ClearStrategy != domain.RepeatClearStrategyNarrowToManualFallback ||
		slices.Contains(clearRes.Budget.AvailableActions, "request_review") ||
		!slices.Contains(clearRes.Budget.AvailableActions, "rework_and_resubmit_new_revision") {
		t.Fatalf("unexpected post-clear HTTP budget actions: %+v", clearRes)
	}
}

func runAPIFailedCandidateReviewOp(t *testing.T, f *workAPI, projID, reqID string, card domain.RequestCard, sha string, gating int, truncated bool) domain.RequestTechOp {
	t.Helper()
	ctx := t.Context()
	opRes, err := f.store.CreateRequestTechOp(ctx, store.RequestTarget{Actor: domain.Coordinator, RequestID: reqID, CardID: card.ID}, uuid.NewV4().String(), domain.CreateTechOpInput{
		Kind: domain.TechOpKindCandidateReview, CardID: card.ID, ExpectedVersion: card.Version, Revision: sha,
	}, store.TechOpPolicy{MaxReviewRounds: 5})
	if err != nil {
		t.Fatal(err)
	}
	op := workDecode[domain.RequestTechOp](t, opRes.Body)
	w, err := f.store.ClaimProjectWork(ctx, projID, store.ProjectWorkClaimOptions{MaxConcurrent: 2, ReviewMaxRounds: 5})
	if err != nil || w == nil || w.TechOp == nil || w.TechOp.Op.ID != op.ID {
		t.Fatalf("claim techop: %+v err=%v", w, err)
	}
	if err := f.store.MarkTechOpBudgetConsumed(ctx, w.TechOp.Op.ID, w.TechOp.Op.Claim); err != nil {
		t.Fatal(err)
	}
	fin, err := f.store.FinishTechOp(ctx, w.TechOp.Op.ID, w.TechOp.Op.Claim, store.TechOpFinish{
		Status: domain.TechOpStatusFailed, BudgetConsumed: true, ErrorCode: "review_failed",
		Summary: "gating findings", GatingCount: gating, FindingsTruncated: truncated,
		Findings: []domain.TechOpFinding{{
			FindingID: "cand-f-" + sha[:6],
			Severity:  "major", File: "a.txt", Line: 2,
			Title:   "Missing tenant authz guard",
			Body:    "Criterion: tenant_authz_enforced\nMechanism: pre_write_tenant_guard\nEffect: cross_tenant_write_allowed\n",
			Message: "observed",
		}},
		Policy: store.TechOpPolicy{MaxReviewRounds: 5},
	})
	if err != nil {
		t.Fatal(err)
	}
	return fin
}

// Observable failure: GET /acp/v1/requests/{req}/cards/{card}/reviews/{opID}
// for a candidate_review repeat-stop must pass strict OpenAPI 3.0.3 response
// validation (non-null finding sources/lenses arrays, populated heuristic
// annotations and lineage, gating_count, findings_truncated, and contract_boundary).
func TestAPICandidateRepeatStopSingleReviewGETConformsToOpenAPI(t *testing.T) {
	f, proj := setupMVPContractAPIFixture(t)
	created := workDecode[domain.Request](t, f.call(f.owner, http.MethodPost, "/acp/v1/requests", uuid.NewV4().String(), map[string]any{
		"project_id":    proj.ID,
		"goal":          "Candidate repeat-stop OpenAPI single review GET",
		"review_policy": domain.RequestReviewPolicyMVP,
	}, http.StatusOK))
	coord := workDecode[app.RequestCredential](t, f.call(f.owner, http.MethodGet, "/acp/v1/requests/"+created.ID+"/credentials/coordinator", "", nil, http.StatusOK))
	f.call(coord, http.MethodPost, "/acp/v1/requests/"+created.ID+"/start", uuid.NewV4().String(), map[string]any{}, http.StatusOK)
	card := workDecode[domain.RequestCard](t, f.call(coord, http.MethodPost, "/acp/v1/requests/"+created.ID+"/cards", uuid.NewV4().String(), map[string]any{
		"title": "Cand Task",
		"spec": map[string]any{
			"expected_result": "R", "acceptance_criteria": "A", "verification_method": "V",
		},
	}, http.StatusOK))
	dev := workDecode[app.RequestCredential](t, f.call(f.owner, http.MethodGet, "/acp/v1/requests/"+created.ID+"/credentials/"+card.ID, "", nil, http.StatusOK))
	card = workDecode[domain.RequestCard](t, f.call(dev, http.MethodPost, "/acp/v1/requests/"+created.ID+"/cards/"+card.ID+"/transition", uuid.NewV4().String(), map[string]any{
		"state": "development", "expected_version": card.Version,
	}, http.StatusOK))
	cardWS, found, err := f.store.CardWorkspace(t.Context(), card.ID)
	if err != nil || !found {
		t.Fatalf("CardWorkspace missing: found=%v err=%v", found, err)
	}

	sha1 := commitAPIWorktreeFile(t, cardWS.WorktreePath, "a.txt", "v1\n", "v1")
	card = workDecode[domain.RequestCard](t, f.call(dev, http.MethodPost, "/acp/v1/requests/"+created.ID+"/cards/"+card.ID+"/transition", uuid.NewV4().String(), map[string]any{
		"state": "review", "expected_version": card.Version, "revision": sha1, "evidence": "v1",
	}, http.StatusOK))
	op1 := runAPIFailedCandidateReviewOp(t, f, proj.ID, created.ID, card, sha1, 1, false)
	card = workDecode[domain.RequestCard](t, f.call(f.owner, http.MethodGet, "/acp/v1/requests/"+created.ID+"/cards/"+card.ID, "", nil, http.StatusOK))

	sha2 := commitAPIWorktreeFile(t, cardWS.WorktreePath, "a.txt", "v2\n", "v2")
	card = workDecode[domain.RequestCard](t, f.call(dev, http.MethodPost, "/acp/v1/requests/"+created.ID+"/cards/"+card.ID+"/transition", uuid.NewV4().String(), map[string]any{
		"state": "review", "expected_version": card.Version, "review_action": "resubmit", "revision": sha2, "evidence": "v2",
	}, http.StatusOK))
	op2 := runAPIFailedCandidateReviewOp(t, f, proj.ID, created.ID, card, sha2, 201, true)

	// f.call runs kin-openapi checkContract on the exact wire JSON!
	raw := f.call(f.owner, http.MethodGet, "/acp/v1/requests/"+created.ID+"/cards/"+card.ID+"/reviews/"+op2.ID, "", nil, http.StatusOK)
	if strings.Contains(string(raw), `"sources":null`) || strings.Contains(string(raw), `"lenses":null`) {
		t.Fatalf("candidate repeat-stop single-review GET serialized null arrays:\n%s", string(raw))
	}
	rv := workDecode[domain.CardReview](t, raw)
	if rv.GatingCount != 201 || !rv.FindingsTruncated || rv.ContractBoundary == nil || !rv.ContractBoundary.FindingsTruncated {
		t.Fatalf("expected native gating_count=201 and findings_truncated=true preserved, got %+v", rv)
	}
	if len(rv.Findings) != 1 || rv.Findings[0].Lineage != domain.FindingLineageRepeated || rv.Findings[0].PriorReviewID != op1.ID ||
		rv.Findings[0].Classification != domain.FindingClassBlockingBreakage || rv.Findings[0].Surface != domain.FindingSurfaceProduct {
		t.Fatalf("expected populated annotations and lineage on projected finding, got %+v", rv.Findings)
	}
	if projected := rv.ToRequestReview(); projected.ContractBoundary == nil || !projected.ContractBoundary.FindingsTruncated {
		t.Fatalf("ToRequestReview dropped ContractBoundary: %+v", projected)
	}
}
