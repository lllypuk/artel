package api

import (
	"encoding/json"
	"net/http"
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

// Observable failure: a caller creating a new coordinator request over HTTP
// without specifying protocol_version (or registering a non-Git project and
// submitting an artifact card) could get the legacy protocol or violate the
// OpenAPI schema on task_result_v1 per-card endpoints.
func TestTaskResultV1DefaultProtocolAndCardEndpointsOpenAPIContract(t *testing.T) {
	f := workAPI{
		t:                  t,
		path:               privateDBPath(t),
		owner:              app.RequestCredential{Token: "test-owner"},
		useDefaultProtocol: true,
	}
	f.reopen()
	t.Cleanup(func() { _ = f.store.Close() })

	// 1. Register a non-Git workspace_mode=none project over HTTP (validated by OpenAPI).
	nonGitDir := t.TempDir()
	projBody := f.call(f.owner, http.MethodPost, "/v1/projects", uuid.NewV4().String(), map[string]any{
		"name":           "NonGitContract",
		"root_path":      nonGitDir,
		"workspace_mode": domain.ProjectWorkspaceModeNone,
	}, http.StatusCreated)
	var proj domain.Project
	if err := json.Unmarshal(projBody, &proj); err != nil {
		t.Fatal(err)
	}
	if proj.WorkspaceMode != domain.ProjectWorkspaceModeNone {
		t.Fatalf("expected workspace_mode=none, got %q", proj.WorkspaceMode)
	}

	// 2. Create a coordinator request omitting protocol_version -> defaults to task_result_v1!
	req := workDecode[domain.Request](t, f.call(f.owner, http.MethodPost, "/acp/v1/requests", uuid.NewV4().String(), map[string]any{
		"project_id": proj.ID,
		"goal":       "Produce standalone audited report artifact",
	}, http.StatusOK))
	if req.ProtocolVersion != domain.RequestProtocolTaskResult {
		t.Fatalf("expected default protocol_version=%q, got %q", domain.RequestProtocolTaskResult, req.ProtocolVersion)
	}

	coord := workDecode[app.RequestCredential](t, f.call(f.owner, http.MethodGet, "/acp/v1/requests/"+req.ID+"/credentials/coordinator", "", nil, http.StatusOK))
	f.call(coord, http.MethodPost, "/acp/v1/requests/"+req.ID+"/start", uuid.NewV4().String(), map[string]any{}, http.StatusOK)

	// 3. Add artifact task with executable TaskSpec; validate card, results, diff, budget, checks, deliveries, and events against OpenAPI.
	card := workDecode[domain.RequestCard](t, f.call(coord, http.MethodPost, "/acp/v1/requests/"+req.ID+"/cards", uuid.NewV4().String(), map[string]any{
		"title": "Audit Report",
		"spec": map[string]any{
			"subject":             "Q4 audit",
			"expected_result":     "Markdown audit report",
			"deliverable_kind":    domain.DeliverableKindArtifact,
			"delivery_target":     domain.DeliveryTargetLocal,
			"acceptance_criteria": "Covers findings and mitigations",
			"verification_method": "Coordinator inspection",
		},
	}, http.StatusOK))

	dev := workDecode[app.RequestCredential](t, f.call(f.owner, http.MethodGet, "/acp/v1/requests/"+req.ID+"/credentials/"+card.ID, "", nil, http.StatusOK))
	card = workDecode[domain.RequestCard](t, f.call(dev, http.MethodPost, "/acp/v1/requests/"+req.ID+"/cards/"+card.ID+"/transition", uuid.NewV4().String(), map[string]any{
		"state":            "development",
		"expected_version": card.Version,
	}, http.StatusOK))
	card = workDecode[domain.RequestCard](t, f.call(dev, http.MethodPost, "/acp/v1/requests/"+req.ID+"/cards/"+card.ID+"/transition", uuid.NewV4().String(), map[string]any{
		"state":               "review",
		"expected_version":    card.Version,
		"artifact_content":    "# Audit Report\n\nAll checks verified.\n",
		"artifact_media_type": "text/markdown",
		"evidence":            "Checked all 3 findings",
	}, http.StatusOK))
	card = workDecode[domain.RequestCard](t, f.call(coord, http.MethodPost, "/acp/v1/requests/"+req.ID+"/cards/"+card.ID+"/transition", uuid.NewV4().String(), map[string]any{
		"state":            "review",
		"review_action":    domain.CardReviewActionAccept,
		"expected_version": card.Version,
		"reason":           "Artifact satisfies criteria",
	}, http.StatusOK))
	if card.State != "done" {
		t.Fatalf("expected artifact card state=done after accept, got %q", card.State)
	}

	// Validate per-card read endpoints against OpenAPI!
	f.call(f.owner, http.MethodGet, "/acp/v1/requests/"+req.ID+"/cards/"+card.ID+"/results", "", nil, http.StatusOK)
	f.call(f.owner, http.MethodGet, "/acp/v1/requests/"+req.ID+"/cards/"+card.ID+"/reviews/budget", "", nil, http.StatusOK)
	f.call(f.owner, http.MethodGet, "/acp/v1/requests/"+req.ID+"/cards/"+card.ID+"/reviews", "", nil, http.StatusOK)
	f.call(f.owner, http.MethodGet, "/acp/v1/requests/"+req.ID+"/cards/"+card.ID+"/checks", "", nil, http.StatusOK)
	f.call(f.owner, http.MethodGet, "/acp/v1/requests/"+req.ID+"/cards/"+card.ID+"/deliveries", "", nil, http.StatusOK)
	diffRaw := f.call(f.owner, http.MethodGet, "/v1/requests/"+req.ID+"/cards/"+card.ID+"/diff", "", nil, http.StatusOK)
	var diff domain.RequestDiffPatch
	if err := json.Unmarshal(diffRaw, &diff); err != nil || diff.UnavailableReason != "artifact_deliverable" {
		t.Fatalf("expected artifact_deliverable diff notice, got %s err=%v", diffRaw, err)
	}

	// Close without Git revision -> validates WorkRequest + WorkResult + events against OpenAPI!
	closed := workDecode[domain.Request](t, f.call(coord, http.MethodPost, "/acp/v1/requests/"+req.ID+"/close", uuid.NewV4().String(), map[string]any{
		"verification": "Artifact reviewed and verified",
		"summary":      "Delivered verified Q4 audit report without Git",
	}, http.StatusOK))
	if closed.State != "done" || closed.TaskProgress == nil || closed.TaskProgress.Completed != 1 {
		t.Fatalf("unexpected closed artifact request: %+v", closed)
	}
	evPage := workDecode[store.RequestEventPage](t, f.call(f.owner, http.MethodGet, "/acp/v1/events?request_id="+req.ID, "", nil, http.StatusOK))
	if len(evPage.Events) < 3 {
		t.Fatalf("expected card_result_accepted + card_done + request_completed events, got %+v", evPage.Events)
	}
}

// Observable failure (Revmux #05, #19, #20, #27, #28, #39): Git task_result_v1
// cards returning workspace.branch=artel/task/<uuid> and review_budget, plus
// card-checks query params (revision/after/limit), card-run-checks optional
// expected_result_version CAS, EditProject workspace_mode rejection, and
// owner rejection on POST /cards/{card}/reviews must all conform to OpenAPI.
func TestTaskResultV1GitCardReviewBudgetChecksAndExpectedResultVersionOpenAPI(t *testing.T) {
	ctx := t.Context()
	dataDir := filepath.Join(t.TempDir(), "data")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	f := workAPI{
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

	projBody := f.call(f.owner, http.MethodPost, "/v1/projects", uuid.NewV4().String(), map[string]any{
		"name":        "GitContractRevmux",
		"root_path":   repoDir,
		"review_mode": domain.ReviewModeRevmux,
		"acceptance_checks": []map[string]any{{
			"id": "unit", "kind": domain.AcceptanceCheckKindIntegration, "profile": "unit",
		}},
	}, http.StatusCreated)
	var proj domain.Project
	if err := json.Unmarshal(projBody, &proj); err != nil {
		t.Fatal(err)
	}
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
				Review:      &acp.ReviewConfig{Binary: "/bin/true", ConfigDir: profHome, Home: profHome, TimeoutSeconds: 30, MaxRounds: 2},
				DeliveryChecks: &acp.DeliveryChecksConfig{
					Default:        "unit",
					TimeoutSeconds: 30,
					Checks:         map[string]acp.DeliveryCheck{"unit": {Command: []string{"/bin/true"}}},
				},
			},
		},
	}, nil)
	if err != nil {
		t.Fatalf("NewACPRuntime: %v", err)
	}
	ws := app.NewRequestWorkspacesWithRuntime(f.store, dataDir, rt)
	f.handler = protectWorkFixture(t, f.store, f.owner.Token, "127.0.0.1:7331", New(ctx, f.store, WithRequestWorkspaces(ws), WithACPRuntime(rt)))

	// PATCH /v1/projects/{id} MUST reject immutable workspace_mode (removed from EditProject schema).
	f.call(f.owner, http.MethodPatch, "/v1/projects/"+proj.ID, uuid.NewV4().String(), map[string]any{
		"expected_version": proj.Version,
		"workspace_mode":   domain.ProjectWorkspaceModeNone,
	}, http.StatusBadRequest)

	req := workDecode[domain.Request](t, f.call(f.owner, http.MethodPost, "/acp/v1/requests", uuid.NewV4().String(), map[string]any{
		"project_id": proj.ID,
		"goal":       "Verify Git task card OpenAPI schemas",
	}, http.StatusOK))
	coord := workDecode[app.RequestCredential](t, f.call(f.owner, http.MethodGet, "/acp/v1/requests/"+req.ID+"/credentials/coordinator", "", nil, http.StatusOK))
	f.call(coord, http.MethodPost, "/acp/v1/requests/"+req.ID+"/start", uuid.NewV4().String(), map[string]any{}, http.StatusOK)

	card := workDecode[domain.RequestCard](t, f.call(coord, http.MethodPost, "/acp/v1/requests/"+req.ID+"/cards", uuid.NewV4().String(), map[string]any{
		"title": "Git Task",
		"spec": map[string]any{
			"subject":             "code",
			"expected_result":     "commit",
			"deliverable_kind":    domain.DeliverableKindGit,
			"delivery_target":     domain.DeliveryTargetLocal,
			"acceptance_criteria": "passes tests",
			"verification_method": "unit + revmux",
		},
	}, http.StatusOK))
	dev := workDecode[app.RequestCredential](t, f.call(f.owner, http.MethodGet, "/acp/v1/requests/"+req.ID+"/credentials/"+card.ID, "", nil, http.StatusOK))
	card = workDecode[domain.RequestCard](t, f.call(dev, http.MethodPost, "/acp/v1/requests/"+req.ID+"/cards/"+card.ID+"/transition", uuid.NewV4().String(), map[string]any{
		"state":            "development",
		"expected_version": card.Version,
	}, http.StatusOK))
	cardWS, found, err := f.store.CardWorkspace(ctx, card.ID)
	if err != nil || !found {
		t.Fatalf("CardWorkspace missing: found=%v err=%v", found, err)
	}
	if err := os.WriteFile(filepath.Join(cardWS.WorktreePath, "feat.txt"), []byte("ok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, cardWS.WorktreePath, "add", "feat.txt")
	runGitTest(t, cardWS.WorktreePath, "-c", "user.name=Dev", "-c", "user.email=dev@example.invalid", "commit", "-qm", "feat")
	sha := runGitTest(t, cardWS.WorktreePath, "rev-parse", "HEAD")

	card = workDecode[domain.RequestCard](t, f.call(dev, http.MethodPost, "/acp/v1/requests/"+req.ID+"/cards/"+card.ID+"/transition", uuid.NewV4().String(), map[string]any{
		"state":            "review",
		"expected_version": card.Version,
		"revision":         sha,
		"evidence":         "unit tested",
	}, http.StatusOK))

	// GET /cards/{card} validates WorkCard with workspace.branch=artel/task/<uuid> AND review_budget against OpenAPI!
	readCard := workDecode[domain.RequestCard](t, f.call(f.owner, http.MethodGet, "/acp/v1/requests/"+req.ID+"/cards/"+card.ID, "", nil, http.StatusOK))
	if readCard.Workspace == nil || !strings.HasPrefix(readCard.Workspace.Branch, "artel/task/") || readCard.ReviewBudget == nil {
		t.Fatalf("expected task branch workspace and review_budget on card read, got %+v", readCard)
	}

	// POST /cards/{card}/checks/run with explicit 0 or -1 MUST fail HTTP 400 without queueing any run!
	f.call(coord, http.MethodPost, "/acp/v1/requests/"+req.ID+"/cards/"+card.ID+"/checks/run", uuid.NewV4().String(), map[string]any{
		"revision":                sha,
		"expected_result_version": 0,
	}, http.StatusBadRequest)
	f.call(coord, http.MethodPost, "/acp/v1/requests/"+req.ID+"/cards/"+card.ID+"/checks/run", uuid.NewV4().String(), map[string]any{
		"revision":                sha,
		"expected_result_version": -1,
	}, http.StatusBadRequest)
	emptySnap := workDecode[domain.CardAcceptanceSnapshot](t, f.call(f.owner, http.MethodGet,
		"/acp/v1/requests/"+req.ID+"/cards/"+card.ID+"/checks?revision="+sha, "", nil, http.StatusOK))
	if len(emptySnap.Runs) != 0 {
		t.Fatalf("expected 0 check runs queued after rejected 0/-1 expected_result_version, got %d", len(emptySnap.Runs))
	}

	// POST /cards/{card}/checks/run with mismatched expected_result_version=2 -> 409; matching expected_result_version=1 -> 200!
	f.call(coord, http.MethodPost, "/acp/v1/requests/"+req.ID+"/cards/"+card.ID+"/checks/run", uuid.NewV4().String(), map[string]any{
		"revision":                sha,
		"expected_result_version": 2,
	}, http.StatusConflict)
	f.call(coord, http.MethodPost, "/acp/v1/requests/"+req.ID+"/cards/"+card.ID+"/checks/run", uuid.NewV4().String(), map[string]any{
		"revision":                sha,
		"expected_result_version": 1,
	}, http.StatusOK)

	// GET /cards/{card}/checks?revision=...&after=0&limit=10 validates query params + CardAcceptanceSnapshot against OpenAPI!
	snap := workDecode[domain.CardAcceptanceSnapshot](t, f.call(f.owner, http.MethodGet,
		"/acp/v1/requests/"+req.ID+"/cards/"+card.ID+"/checks?revision="+sha+"&after=0&limit=10", "", nil, http.StatusOK))
	if snap.Revision != sha || len(snap.Runs) != 1 {
		t.Fatalf("unexpected card-checks filtered snapshot: %+v", snap)
	}

	// GET /cards/{card}/results supports pagination (after/limit) and exact version lookup against OpenAPI!
	f.call(f.owner, http.MethodGet, "/acp/v1/requests/"+req.ID+"/cards/"+card.ID+"/results?after=0&limit=10", "", nil, http.StatusOK)
	f.call(f.owner, http.MethodGet, "/acp/v1/requests/"+req.ID+"/cards/"+card.ID+"/results?version=1", "", nil, http.StatusOK)

	// Git child depending on an artifact card can read the upstream artifact's card-results, while an unrelated sibling gets 403!
	artCard := workDecode[domain.RequestCard](t, f.call(coord, http.MethodPost, "/acp/v1/requests/"+req.ID+"/cards", uuid.NewV4().String(), map[string]any{
		"title": "Upstream Artifact",
		"spec": map[string]any{
			"subject": "spec", "expected_result": "design doc", "deliverable_kind": domain.DeliverableKindArtifact,
			"delivery_target": domain.DeliveryTargetLocal, "acceptance_criteria": "clear", "verification_method": "review",
		},
	}, http.StatusOK))
	artDev := workDecode[app.RequestCredential](t, f.call(f.owner, http.MethodGet, "/acp/v1/requests/"+req.ID+"/credentials/"+artCard.ID, "", nil, http.StatusOK))
	artCard = workDecode[domain.RequestCard](t, f.call(artDev, http.MethodPost, "/acp/v1/requests/"+req.ID+"/cards/"+artCard.ID+"/transition", uuid.NewV4().String(), map[string]any{
		"state": "development", "expected_version": artCard.Version,
	}, http.StatusOK))
	artCard = workDecode[domain.RequestCard](t, f.call(artDev, http.MethodPost, "/acp/v1/requests/"+req.ID+"/cards/"+artCard.ID+"/transition", uuid.NewV4().String(), map[string]any{
		"state": "review", "expected_version": artCard.Version, "artifact_content": "# Upstream Spec\n", "evidence": "verified",
	}, http.StatusOK))
	childGit := workDecode[domain.RequestCard](t, f.call(coord, http.MethodPost, "/acp/v1/requests/"+req.ID+"/cards", uuid.NewV4().String(), map[string]any{
		"title": "Dependent Git Child", "depends_on": []string{artCard.ID},
		"spec": map[string]any{
			"subject": "code", "expected_result": "impl", "deliverable_kind": domain.DeliverableKindGit,
			"delivery_target": domain.DeliveryTargetLocal, "acceptance_criteria": "ok", "verification_method": "test",
		},
	}, http.StatusOK))
	childDev := workDecode[app.RequestCredential](t, f.call(f.owner, http.MethodGet, "/acp/v1/requests/"+req.ID+"/credentials/"+childGit.ID, "", nil, http.StatusOK))
	f.call(childDev, http.MethodGet, "/acp/v1/requests/"+req.ID+"/cards/"+artCard.ID+"/results?version=1", "", nil, http.StatusOK)
	f.call(dev, http.MethodGet, "/acp/v1/requests/"+req.ID+"/cards/"+artCard.ID+"/results?version=1", "", nil, http.StatusForbidden)

	// POST /cards/{card}/reviews as owner MUST be rejected (coordinator-only endpoint per OpenAPI security).
	f.call(f.owner, http.MethodPost, "/acp/v1/requests/"+req.ID+"/cards/"+card.ID+"/reviews", uuid.NewV4().String(), map[string]any{
		"revision":     sha,
		"verification": "owner attempt",
	}, http.StatusForbidden)
}
