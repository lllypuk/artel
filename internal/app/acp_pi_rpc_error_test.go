package app

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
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
//   - never leak raw RPC messages, HTML, URLs, tokens, headers, or prompts
//     across the real acp.Run -> workers.turn -> store -> channel pipeline;
//   - preserve confirmed final handoffs (handed_off=2 -> idle), keep RPC
//     diagnostics on cleanup-deadline timeout, and allow safe owner resumption.
func TestACPWorkersPiRPCErrorHTMLDiagnosticsNoLeakNoBlindRetry(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not installed")
	}
	fx := setupSandboxReadinessFixture(t)
	script := filepath.Join(t.TempDir(), "fake-pi-acp-worker.py")
	writeFakePiRPCErrorAdapter(t, script)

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

	assertPiRunningRPCErrorEndToEnd(t, fx, workers, ws, script, true)
	assertPiRunningRPCErrorEndToEnd(t, fx, workers, ws, script, false)
	assertPiFinalHandoffPreservedOnRPCError(t, fx, ws)
	assertPiSetupAndTimeoutRPCErrorDiagnostics(t, fx)
}

func writeFakePiRPCErrorAdapter(t *testing.T, script string) {
	t.Helper()
	body := `#!/usr/bin/env python3
import json, sys
mode = sys.argv[1]
def send(obj):
    sys.stdout.write(json.dumps(obj) + "\n")
    sys.stdout.flush()
while True:
    line = sys.stdin.readline()
    if not line:
        break
    line = line.strip()
    if not line:
        continue
    msg = json.loads(line)
    mid = msg.get("id")
    m = msg.get("method", "")
    if m == "initialize":
        send({"jsonrpc":"2.0","id":mid,"result":{"protocolVersion":1,"agentInfo":{"name":"openma-pi-acp","version":"0.1.9"},"agentCapabilities":{"loadSession":True}}})
    elif m == "session/new":
        send({"jsonrpc":"2.0","id":mid,"result":{"sessionId":"pi-sess-1","configOptions":[{"id":"model","name":"Model","category":"model","type":"select","currentValue":"openai-codex/gpt-6.3-astra","options":[{"value":"openai-codex/gpt-6.3-astra","name":"astra"}]}]}})
    elif m == "session/set_config_option":
        send({"jsonrpc":"2.0","id":mid,"result":{"configOptions":[{"id":"model","name":"Model","category":"model","type":"select","currentValue":"openai-codex/gpt-6.3-astra","options":[{"value":"openai-codex/gpt-6.3-astra","name":"astra"}]}]}})
    elif m == "session/prompt":
        if mode == "html":
            pad = "x" * (70 * 1024)
            send({"jsonrpc":"2.0","id":mid,"error":{"code":-32000,"message":"upstream error CANARY_MSG_SECRET","data":{"body":"<!DOCTYPE html><html><body>Unable to load site CANARY_HTML_SECRET Bearer CANARY_TOKEN https://api.example/x?token=CANARY_QUERY " + pad + "</body></html>","header":"Cookie: CANARY_COOKIE"}}})
        else:
            send({"jsonrpc":"2.0","id":mid,"error":{"code":-32000,"message":"plain upstream error CANARY_PLAIN_SECRET Bearer CANARY_TOKEN","data":{"env":"CANARY_ENV"}}})
`
	if err := os.WriteFile(script, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	// #nosec G302 -- test fixture executable
	if err := os.Chmod(script, 0o700); err != nil {
		t.Fatal(err)
	}
}

func assertPiRunningRPCErrorEndToEnd(t *testing.T, fx sandboxReadinessFixture, workers *ACPWorkers, ws *RequestWorkspaces, script string, htmlErr bool) {
	t.Helper()
	mode := "plain"
	if htmlErr {
		mode = "html"
	}
	piProfile := acp.Profile{
		Command: []string{script, mode},
		Home:    fx.agentHome,
		Model:   "openai-codex/gpt-6.3-astra",
	}
	cfg := acp.Config{
		Artelctl: fx.artelctlBin,
		Projects: map[string]acp.Project{
			fx.projectID: {Coordinator: piProfile, Developer: piProfile},
		},
	}
	snap := &ACPRuntimeSnapshot{Resolved: acp.ResolvedConfig{Config: cfg}}

	reqRes, err := fx.store.MutateRequest(t.Context(), store.RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), store.RequestInput{
		ProjectID: fx.projectID, Goal: "Pi RPC error diagnostic test CANARY_PROMPT_GOAL", ProtocolVersion: domain.RequestProtocolReviewFlow,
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

	// Hook runACP only to inject one real interim action (handed_off=1 via coordinator->owner message)
	// immediately after BeforePrompt while still executing the REAL acp.Run subprocess exchange!
	origRunACP := runACP
	defer func() { runACP = origRunACP }()
	runACP = func(ctx context.Context, turn acp.Turn) (acp.TurnObservation, error) {
		origBefore := turn.BeforePrompt
		turn.BeforePrompt = func(sessionID string, info acp.SessionInfo) error {
			if err := origBefore(sessionID, info); err != nil {
				return err
			}
			// Real interim action setting handed_off=1 without waking another executor.
			_, mErr := fx.store.MutateRequest(ctx, store.RequestTarget{
				Action: "message", Actor: domain.Coordinator, RequestID: req.ID, Claim: claim.Claim,
			}, uuid.NewV4().String(), store.RequestInput{
				Recipient: domain.RequestOwner, Text: "INTERIM_PROGRESS_MARKER",
			})
			return mErr
		}
		return origRunACP(ctx, turn)
	}

	turnCtx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	reason, obs, _, _, turnErr := workers.turn(turnCtx, fx.instance, snap, claim, piProfile, repoInfo.CommonDir, nil, ws)
	if turnErr != nil || reason == "" {
		t.Fatalf("expected non-empty turn failure reason without fatal err, got reason=%q err=%v", reason, turnErr)
	}
	if err := fx.store.FinishACPWithObservation(t.Context(), claim, reason, obs); err != nil {
		t.Fatal(err)
	}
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
	rawJSON, err := json.Marshal(chRaw)
	if err != nil {
		t.Fatal(err)
	}
	var ch struct {
		Items []domain.ChannelMessage `json:"items"`
	}
	if err := json.Unmarshal(rawJSON, &ch); err != nil {
		t.Fatal(err)
	}
	wantCat := "category=unknown"
	if htmlErr {
		wantCat = "category=unexpected_html_response"
	}
	var blockedText string
	interimCount := 0
	for _, msg := range ch.Items {
		if msg.Text == "INTERIM_PROGRESS_MARKER" {
			interimCount++
		}
		if strings.Contains(msg.Text, "blocked:") {
			blockedText = msg.Text
		}
	}
	if interimCount != 1 {
		t.Fatalf("expected exactly 1 interim progress message (no duplicate action), got %d", interimCount)
	}
	if blockedText == "" {
		t.Fatalf("expected work_blocked channel message, got %+v", ch.Items)
	}
	for _, want := range []string{"turn outcome unknown", "stage=session_prompt", "adapter=pi@0.1.9", "rpc_code=-32000", wantCat} {
		if !strings.Contains(blockedText, want) {
			t.Fatalf("htmlErr=%v blocked notice missing %q: %s", htmlErr, want, blockedText)
		}
	}
	for _, forbid := range []string{
		"<html", "<!doctype", "Unable to load site",
		"CANARY_HTML_SECRET", "CANARY_MSG_SECRET", "CANARY_PLAIN_SECRET",
		"CANARY_TOKEN", "CANARY_QUERY", "CANARY_COOKIE", "CANARY_ENV",
		"CANARY_PROMPT_GOAL", fx.ownerToken,
	} {
		if strings.Contains(blockedText, forbid) {
			t.Fatalf("blocked notice leaked %q: %s", forbid, blockedText)
		}
	}

	// Safe explicit owner resumption after inspection must re-enable claiming without duplicating interim action.
	if _, err := fx.store.MutateRequest(t.Context(), store.RequestTarget{Action: "message", Actor: domain.RequestOwner, RequestID: reqID}, uuid.NewV4().String(), store.RequestInput{
		Recipient: domain.Coordinator, Text: "fixed proxy env; inspect workspace and continue",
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

func assertPiFinalHandoffPreservedOnRPCError(t *testing.T, fx sandboxReadinessFixture, ws *RequestWorkspaces) {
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
	if woken, err := fx.store.ClaimACP(t.Context(), fx.projectID); err != nil || woken == nil || woken.Participant != domain.Coordinator {
		t.Fatalf("expected coordinator woken after preserved handed_off=2, got %+v err=%v", woken, err)
	} else if err := fx.store.FinishACP(t.Context(), woken, "test cleanup"); err != nil {
		t.Fatal(err)
	}
}

func setupPiDeveloperCardReadyForHandoff(t *testing.T, fx sandboxReadinessFixture, ws *RequestWorkspaces) (reqID, cardID, worktreePath string) {
	t.Helper()
	reqRes, err := fx.store.MutateRequest(t.Context(), store.RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), store.RequestInput{
		ProjectID: fx.projectID, Goal: "Pi confirmed handoff preserved on late rpc_error", ProtocolVersion: domain.RequestProtocolReviewFlow,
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

func assertPiSetupAndTimeoutRPCErrorDiagnostics(t *testing.T, fx sandboxReadinessFixture) {
	t.Helper()
	// 1. Setup-stage session_new HTML RPC error carries safe metadata and never retries.
	reqRes, err := fx.store.MutateRequest(t.Context(), store.RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), store.RequestInput{
		ProjectID: fx.projectID, Goal: "Pi setup session_new HTML RPC error", ProtocolVersion: domain.RequestProtocolReviewFlow,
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
	assertChannelContains(t, fx.store, req.ID, "stage=session_new, adapter=pi@0.1.9, rpc_code=-32000, category=unexpected_html_response")

	// 2. Cleanup-deadline timeout after captured session_prompt RPC error must still preserve RPC metadata.
	reqRes2, err := fx.store.MutateRequest(t.Context(), store.RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), store.RequestInput{
		ProjectID: fx.projectID, Goal: "Pi cleanup-deadline timeout preserves RPC diagnostic", ProtocolVersion: domain.RequestProtocolReviewFlow,
	})
	if err != nil {
		t.Fatal(err)
	}
	var req2 domain.Request
	if err := json.Unmarshal(reqRes2.Body, &req2); err != nil {
		t.Fatal(err)
	}
	claim2, err := fx.store.ClaimACP(t.Context(), fx.projectID)
	if err != nil || claim2 == nil {
		t.Fatalf("claim2 failed: %+v err=%v", claim2, err)
	}
	if err := fx.store.StartACPPrompt(t.Context(), claim2, "pi-timeout-sess", "prof-key"); err != nil {
		t.Fatal(err)
	}
	obs2 := store.ACPTurnFinish{
		Adapter:          &adapter,
		AdapterVersion:   &version,
		FailureKind:      acp.FailureTimeout,
		FailureStage:     "session_prompt",
		RPCCode:          &code,
		RPCErrorCategory: acp.RPCErrorCategoryUnexpectedHTMLResponse,
	}
	if err := fx.store.FinishACPWithObservation(t.Context(), claim2, "ACP turn timed out", obs2); err != nil {
		t.Fatal(err)
	}
	assertChannelContains(t, fx.store, req2.ID, "stage=session_prompt, adapter=pi@0.1.9, rpc_code=-32000, category=unexpected_html_response")
}
