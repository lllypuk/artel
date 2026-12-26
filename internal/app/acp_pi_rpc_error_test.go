package app

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/acp"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

// Observable failure (issue #4): when session/prompt returns JSON-RPC -32000
// with an HTML error body (e.g. Pi ACP missing proxy env), Artel must:
//   - record a blocked unknown outcome (NOT false success, NOT blind retry);
//   - surface only safe stage, adapter@version, rpc_code, and category
//     ("unexpected_html_response" for HTML, "unknown" for non-HTML -32000);
//   - never leak raw RPC messages, HTML, URLs, tokens, headers, or prompts;
//   - preserve confirmed final handoffs (handed_off=2 -> idle) and allow safe
//     owner resumption after inspection.
func TestACPWorkersPiRPCErrorHTMLDiagnosticsNoLeakNoBlindRetry(t *testing.T) {
	fx := setupSandboxReadinessFixture(t)
	piProfile := acp.Profile{
		Command: []string{fx.codexBin},
		Home:    fx.agentHome,
		Model:   "openai-codex/gpt-6.3-astra",
	}
	cfg := acp.Config{
		Artelctl: fx.artelctlBin,
		Projects: map[string]acp.Project{
			fx.projectID: {Coordinator: piProfile, Developer: piProfile},
		},
	}
	ws := NewRequestWorkspaces(fx.store, fx.paths.DataDir)
	workers := &ACPWorkers{
		Database:   fx.store,
		Paths:      fx.paths,
		OwnerToken: fx.ownerToken,
		Endpoint:   "https://127.0.0.1:7331",
		Workspaces: ws,
	}
	if err := prepareGrantDirectory(workers.grantDirectory(fx.instance)); err != nil {
		t.Fatal(err)
	}
	snap := &ACPRuntimeSnapshot{Resolved: acp.ResolvedConfig{Config: cfg}}

	assertPiRunningRPCErrorCase(t, fx, workers, snap, ws, piProfile, true)
	assertPiRunningRPCErrorCase(t, fx, workers, snap, ws, piProfile, false)
	assertPiFinalHandoffPreservedOnRPCError(t, fx, workers, snap, ws, piProfile)
	assertPiSetupRPCErrorCarriesSafeCategoryAndNoRetry(t, fx, workers, snap, ws, piProfile)
}

func assertPiRunningRPCErrorCase(t *testing.T, fx sandboxReadinessFixture, workers *ACPWorkers, snap *ACPRuntimeSnapshot, ws *RequestWorkspaces, piProfile acp.Profile, htmlErr bool) {
	t.Helper()
	reqRes, err := fx.store.MutateRequest(t.Context(), store.RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), store.RequestInput{
		ProjectID: fx.projectID, Goal: "Pi RPC error diagnostic test CANARY_PROMPT_GOAL",
	})
	if err != nil {
		t.Fatal(err)
	}
	var req domain.Request
	if err := json.Unmarshal(reqRes.Body, &req); err != nil {
		t.Fatal(err)
	}
	claim, err := fx.store.ClaimACP(t.Context(), fx.projectID)
	if err != nil || claim == nil {
		t.Fatalf("claim failed: %+v err=%v", claim, err)
	}
	inspectRepo, _ := currentRepoInspector()
	repoInfo, err := inspectRepo(t.Context(), claim.Workspace)
	if err != nil {
		t.Fatal(err)
	}

	origRunACP := runACP
	defer func() { runACP = origRunACP }()
	runACP = func(ctx context.Context, turn acp.Turn) (acp.TurnObservation, error) {
		adapter, version := acp.AdapterPi, "0.1.9"
		if err := turn.BeforePrompt("pi-sess-1", acp.SessionInfo{Adapter: &adapter, AdapterVersion: &version}); err != nil {
			return acp.TurnObservation{}, err
		}
		// Simulate one accepted interim action (handed_off=1) BEFORE session/prompt fails with -32000.
		if _, err := fx.store.MutateRequest(ctx, store.RequestTarget{
			Action: "start", Actor: domain.Coordinator, RequestID: req.ID, Claim: claim.Claim,
		}, uuid.NewV4().String(), store.RequestInput{}); err != nil {
			return acp.TurnObservation{}, err
		}
		code := -32000
		cat := acp.RPCErrorCategoryUnknown
		if htmlErr {
			cat = acp.RPCErrorCategoryUnexpectedHTMLResponse
		}
		return acp.TurnObservation{
			SessionInfo:      acp.SessionInfo{Adapter: &adapter, AdapterVersion: &version},
			PromptStarted:    true,
			FailureKind:      acp.FailureRPCError,
			FailureStage:     "session_prompt",
			RPCCode:          &code,
			RPCErrorCategory: cat,
		}, errFakeRPCRefused
	}

	reason, obs, _, _, turnErr := workers.turn(t.Context(), fx.instance, snap, claim, piProfile, repoInfo.CommonDir, nil, ws)
	if turnErr != nil || reason == "" {
		t.Fatalf("expected non-empty turn failure reason without fatal err, got reason=%q err=%v", reason, turnErr)
	}
	if err := fx.store.FinishACPWithObservation(t.Context(), claim, reason, obs); err != nil {
		t.Fatal(err)
	}

	// Must block with zero blind retries: immediate ClaimACP must return nil!
	if next, err := fx.store.ClaimACP(t.Context(), fx.projectID); err != nil || next != nil {
		t.Fatalf("unknown RPC error outcome must NEVER blind-retry, got claim=%+v err=%v", next, err)
	}
	assertPiRunningRPCErrorChannelAndResume(t, fx, req.ID, htmlErr)
}

func assertPiRunningRPCErrorChannelAndResume(t *testing.T, fx sandboxReadinessFixture, reqID string, htmlErr bool) {
	t.Helper()
	chRaw, err := fx.store.ReadRequest(t.Context(), store.RequestTarget{Action: "channel", Actor: domain.RequestOwner, RequestID: reqID}, store.RequestQuery{})
	if err != nil {
		t.Fatal(err)
	}
	chJSONBytes, err := json.Marshal(chRaw)
	if err != nil {
		t.Fatal(err)
	}
	chJSON := string(chJSONBytes)
	wantCat := "category=unknown"
	if htmlErr {
		wantCat = "category=unexpected_html_response"
	}
	for _, want := range []string{"turn outcome unknown", "stage=session_prompt", "adapter=pi@0.1.9", "rpc_code=-32000", wantCat} {
		if !strings.Contains(chJSON, want) {
			t.Fatalf("htmlErr=%v channel notice missing %q: %s", htmlErr, want, chJSON)
		}
	}
	for _, forbid := range []string{"<html", "<!doctype", "Unable to load site", "CANARY_PROMPT_GOAL", fx.ownerToken} {
		if strings.Contains(chJSON, forbid) {
			t.Fatalf("channel notice leaked %q: %s", forbid, chJSON)
		}
	}

	// Safe explicit owner resumption after inspection must re-enable claiming.
	if _, err := fx.store.MutateRequest(t.Context(), store.RequestTarget{Action: "message", Actor: domain.RequestOwner, RequestID: reqID}, uuid.NewV4().String(), store.RequestInput{
		Recipient: domain.Coordinator, Text: "fixed NODE_USE_ENV_PROXY=1; inspect workspace and continue",
	}); err != nil {
		t.Fatal(err)
	}
	resumed, err := fx.store.ClaimACP(t.Context(), fx.projectID)
	if err != nil || resumed == nil || resumed.RequestID != reqID {
		t.Fatalf("expected safe owner resumption after message, got %+v err=%v", resumed, err)
	}
	if err := fx.store.FinishACP(t.Context(), resumed, "test cleanup"); err != nil {
		t.Fatal(err)
	}
}

func assertPiFinalHandoffPreservedOnRPCError(t *testing.T, fx sandboxReadinessFixture, _ *ACPWorkers, _ *ACPRuntimeSnapshot, ws *RequestWorkspaces, _ acp.Profile) {
	t.Helper()
	reqID, cardID, worktreePath := setupPiDeveloperCardReadyForHandoff(t, fx, ws)
	devClaim, err := fx.store.ClaimACP(t.Context(), fx.projectID)
	if err != nil || devClaim == nil || devClaim.Participant != cardID {
		t.Fatalf("dev claim failed: %+v err=%v", devClaim, err)
	}
	if err := fx.store.StartACPPrompt(t.Context(), devClaim, "pi-dev-sess", "prof-key"); err != nil {
		t.Fatal(err)
	}
	if _, err := fx.store.MutateRequest(t.Context(), store.RequestTarget{
		Action: "move", Actor: cardID, RequestID: reqID, CardID: cardID, Claim: devClaim.Claim,
	}, uuid.NewV4().String(), store.RequestInput{State: "development", ExpectedVersion: 1}); err != nil {
		t.Fatal(err)
	}
	sha := commitSingleFileInWorktree(t, worktreePath, "pi_ok.txt", "done\n")
	if _, err := fx.store.MutateRequest(t.Context(), store.RequestTarget{
		Action: "move", Actor: cardID, RequestID: reqID, CardID: cardID, Claim: devClaim.Claim,
	}, uuid.NewV4().String(), store.RequestInput{State: "review", ExpectedVersion: 2, Revision: sha}); err != nil {
		t.Fatal(err)
	}
	// Late RPC error AFTER confirmed developer review handoff (handed_off=2) must NOT downgrade to blocked.
	adapter, version := acp.AdapterPi, "0.1.9"
	code := -32000
	obs := store.ACPTurnFinish{
		Adapter:          &adapter,
		AdapterVersion:   &version,
		FailureKind:      acp.FailureRPCError,
		FailureStage:     "session_prompt",
		RPCCode:          &code,
		RPCErrorCategory: acp.RPCErrorCategoryUnexpectedHTMLResponse,
	}
	if err := fx.store.FinishACPWithObservation(t.Context(), devClaim, "session/prompt refused (ACP code -32000)", obs); err != nil {
		t.Fatal(err)
	}
	chRaw, err := fx.store.ReadRequest(t.Context(), store.RequestTarget{Action: "channel", Actor: domain.RequestOwner, RequestID: reqID}, store.RequestQuery{})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(chRaw)
	if strings.Contains(string(b), "blocked:") {
		t.Fatalf("confirmed final handoff (handed_off=2) must NOT be downgraded to blocked on late RPC error: %s", b)
	}
	// Drain woken coordinator claim so subsequent sub-cases start clean.
	if woken, err := fx.store.ClaimACP(t.Context(), fx.projectID); err != nil || woken == nil || woken.Participant != domain.Coordinator {
		t.Fatalf("expected coordinator woken after preserved handed_off=2, got %+v err=%v", woken, err)
	} else if err := fx.store.FinishACP(t.Context(), woken, "test cleanup"); err != nil {
		t.Fatal(err)
	}
}

func setupPiDeveloperCardReadyForHandoff(t *testing.T, fx sandboxReadinessFixture, ws *RequestWorkspaces) (reqID, cardID, worktreePath string) {
	t.Helper()
	reqRes, err := fx.store.MutateRequest(t.Context(), store.RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), store.RequestInput{
		ProjectID: fx.projectID, Goal: "Pi confirmed handoff preserved on late rpc_error",
	})
	if err != nil {
		t.Fatal(err)
	}
	var req domain.Request
	if err := json.Unmarshal(reqRes.Body, &req); err != nil {
		t.Fatal(err)
	}
	coordClaim, err := fx.store.ClaimACP(t.Context(), fx.projectID)
	if err != nil || coordClaim == nil {
		t.Fatalf("coord claim failed: %+v err=%v", coordClaim, err)
	}
	proj, found, err := fx.store.Project(t.Context(), fx.projectID)
	if err != nil || !found {
		t.Fatalf("load project: found=%v err=%v", found, err)
	}
	verified, err := ws.Prepare(t.Context(), req.ID, proj.RootPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := fx.store.StartACPPrompt(t.Context(), coordClaim, "coord-sess", "prof-key"); err != nil {
		t.Fatal(err)
	}
	if _, err := fx.store.MutateRequest(t.Context(), store.RequestTarget{
		Action: "start", Actor: domain.Coordinator, RequestID: req.ID, Claim: coordClaim.Claim,
	}, uuid.NewV4().String(), store.RequestInput{}); err != nil {
		t.Fatal(err)
	}
	cardRes, err := fx.store.MutateRequest(t.Context(), store.RequestTarget{
		Action: "add-card", Actor: domain.Coordinator, RequestID: req.ID, Claim: coordClaim.Claim,
	}, uuid.NewV4().String(), store.RequestInput{Title: "Confirmed card handoff"})
	if err != nil {
		t.Fatal(err)
	}
	var card domain.RequestCard
	if err := json.Unmarshal(cardRes.Body, &card); err != nil {
		t.Fatal(err)
	}
	if err := fx.store.FinishACP(t.Context(), coordClaim, ""); err != nil {
		t.Fatal(err)
	}
	return req.ID, card.ID, verified.Binding.WorktreePath
}

func commitSingleFileInWorktree(t *testing.T, dir, name, body string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit := func(args ...string) string {
		full := append([]string{"-C", dir, "-c", "commit.gpgsign=false", "-c", "core.hooksPath=/dev/null"}, args...)
		// #nosec G204 -- isolated test git command
		cmd := exec.CommandContext(t.Context(), "git", full...)
		cmd.Env = []string{
			"PATH=" + os.Getenv("PATH"),
			"HOME=" + t.TempDir(),
			"GIT_CONFIG_GLOBAL=/dev/null",
			"GIT_CONFIG_NOSYSTEM=1",
			"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com",
		}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	runGit("add", name)
	runGit("commit", "-m", "commit "+name)
	return runGit("rev-parse", "HEAD")
}

func assertPiSetupRPCErrorCarriesSafeCategoryAndNoRetry(t *testing.T, fx sandboxReadinessFixture, workers *ACPWorkers, snap *ACPRuntimeSnapshot, ws *RequestWorkspaces, piProfile acp.Profile) {
	t.Helper()
	reqRes, err := fx.store.MutateRequest(t.Context(), store.RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), store.RequestInput{
		ProjectID: fx.projectID, Goal: "Pi setup session_new HTML RPC error",
	})
	if err != nil {
		t.Fatal(err)
	}
	var req domain.Request
	if err := json.Unmarshal(reqRes.Body, &req); err != nil {
		t.Fatal(err)
	}
	claim, err := fx.store.ClaimACP(t.Context(), fx.projectID)
	if err != nil || claim == nil {
		t.Fatalf("claim failed: %+v err=%v", claim, err)
	}
	adapter, version := acp.AdapterPi, "0.1.9"
	code := -32000
	obs := store.ACPTurnFinish{
		Adapter:          &adapter,
		AdapterVersion:   &version,
		FailureKind:      acp.FailureSession,
		FailureStage:     "session_new",
		RPCCode:          &code,
		RPCErrorCategory: acp.RPCErrorCategoryUnexpectedHTMLResponse,
	}
	if err := fx.store.FinishACPWithObservation(t.Context(), claim, "session/new refused (ACP code -32000)", obs); err != nil {
		t.Fatal(err)
	}
	if next, err := fx.store.ClaimACP(t.Context(), fx.projectID); err != nil || next != nil {
		t.Fatalf("setup HTML RPC error must NOT auto-retry, got %+v err=%v", next, err)
	}
	chRaw, err := fx.store.ReadRequest(t.Context(), store.RequestTarget{Action: "channel", Actor: domain.RequestOwner, RequestID: req.ID}, store.RequestQuery{})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(chRaw)
	for _, want := range []string{"stage=session_new", "adapter=pi@0.1.9", "rpc_code=-32000", "category=unexpected_html_response"} {
		if !strings.Contains(string(b), want) {
			t.Fatalf("setup RPC error notice missing %q: %s", want, b)
		}
	}
}

var errFakeRPCRefused = &fakeRPCRefusedErr{}

type fakeRPCRefusedErr struct{}

func (*fakeRPCRefusedErr) Error() string { return "session/prompt refused (ACP code -32000)" }
