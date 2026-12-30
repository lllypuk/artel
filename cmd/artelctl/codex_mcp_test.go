package main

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
	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/store"
)

func TestMain(m *testing.M) {
	acp.SupervisorEntrypoint()
	os.Exit(m.Run())
}

// TestCodexCoordinatorMCPResubmitAdvancesDependentCard verifies ARTEL-OPS-87-88 #1
// end-to-end with a real artelctl mcp binary, real pinned-TLS arteld HTTP API,
// and a wire-accurate codex-acp 2.13.0 adapter exercising BOTH session/new and
// resumed session/load turns with correlated session/request_permission:
//   - Turn 1 (session/new): coordinator creates card A and dependent card B via MCP.
//   - Developer submits card A (pending_review).
//   - Turn 2 (resumed session/load): coordinator reads state and issues rework via MCP.
//   - Developer resubmits card A (v+1).
//   - Turn 3 (resumed session/load): coordinator reads state and accepts card A via MCP,
//     advancing dependent card B to dependencies_ready=true and claimable work.
//   - Developer MCP session cannot invoke coordinator-only artel_close (zero privilege expansion).
func prepareCodexMCPCoordProfile(t *testing.T) (artelctlBin string, coordProf acp.Profile) {
	t.Helper()
	homeDir := filepath.Join(t.TempDir(), "codex-home")
	binDir := filepath.Join(t.TempDir(), "bin")
	for _, d := range []string{homeDir, binDir} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	artelctlBin = filepath.Join(binDir, "artelctl")
	if !reuseCachedTestBinary("artelctl", artelctlBin, binDir) {
		// #nosec G204 -- Fixed local go build of cmd/artelctl inside test temp dir.
		buildCmd := exec.CommandContext(t.Context(), "go", "build", "-o", artelctlBin, ".")
		if out, err := buildCmd.CombinedOutput(); err != nil {
			t.Fatalf("build artelctl: %v\n%s", err, out)
		}
	}
	fakeCodex := filepath.Join(binDir, "codex-acp")
	writeFakeCodexACPWithRealMCP(t, fakeCodex)
	coordProf = acp.Profile{
		Command:        []string{fakeCodex},
		Home:           homeDir,
		Model:          "gpt-5",
		ArtelTransport: acp.ArtelTransportMCP,
	}
	return artelctlBin, coordProf
}

func runCodexMCPCoordTurn(t *testing.T, env *mcpTestEnv, artelctlBin string, coordProf acp.Profile, step, prevSession string) acp.TurnObservation {
	t.Helper()
	claim, err := env.store.ClaimACP(t.Context(), env.projectID)
	if err != nil || claim == nil || claim.Participant != domain.Coordinator {
		t.Fatalf("step %s: ClaimACP = %+v err=%v", step, claim, err)
	}
	grantFile := filepath.Join(env.grantDir, claim.Claim+".grant")
	statusFile := grantFile + ".mcp-status.json"
	cred := app.NewClaimCredential(env.ownerToken, env.instance, env.requestID, claim.Participant, claim.Claim)
	rec := env.record
	cred.Daemon = &rec
	rawGrant, err := json.Marshal(cred)
	if err != nil || local.WritePrivateFile(grantFile, rawGrant, false) != nil {
		t.Fatalf("write grant: %v", err)
	}
	t.Cleanup(func() {
		_ = os.Remove(grantFile)
		_ = os.Remove(statusFile)
	})
	env.tracker.Begin(claim.Claim)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	obs, err := acp.Run(ctx, acp.Turn{
		Profile:                coordProf,
		Workspace:              env.repo,
		Endpoint:               env.endpoint,
		Artelctl:               artelctlBin,
		CredentialFile:         grantFile,
		RequestID:              env.requestID,
		Participant:            domain.Coordinator,
		PreviousSession:        prevSession,
		Prompt:                 "cli unused",
		MCPPrompt:              "STEP:" + step,
		MCPServer:              &acp.MCPStdioServer{Name: "artel", Command: artelctlBin, Args: []string{"mcp", "--endpoint", env.endpoint, "--agent-file", grantFile, "--status-file", statusFile}},
		MCPRequired:            true,
		MCPAllowUnknownAdapter: true,
		MCPAllowedTools:        acp.ArtelMCPToolsForParticipant(domain.Coordinator),
		BeforePrompt: func(sessionID string, _ acp.SessionInfo) error {
			return env.store.StartACPPrompt(t.Context(), claim, sessionID, coordProf.Key(env.repo))
		},
	})
	if err != nil {
		t.Fatalf("step %s: acp.Run failed: %v (obs=%+v)", step, err, obs)
	}
	stats, _ := env.tracker.ConsumeStats(claim.Claim)
	if stats.Calls == 0 || stats.Errors != 0 {
		t.Fatalf("step %s: expected authenticated MCP API calls with 0 errors, got %+v", step, stats)
	}
	fin := store.ACPTurnFinish{
		Adapter:             obs.Adapter,
		AdapterVersion:      obs.AdapterVersion,
		ArtelTransport:      acp.ArtelTransportMCP,
		MCPAttached:         obs.MCPAttached,
		PermissionApprovals: obs.PermissionApprovals,
		PermissionDenials:   obs.PermissionDenials,
		ChannelState:        store.ACPChannelReached,
		APICalls:            stats.Calls,
		APIErrors:           stats.Errors,
	}
	if err := env.store.FinishACPWithObservation(t.Context(), claim, "", fin); err != nil {
		t.Fatalf("step %s: FinishACPWithObservation failed: %v", step, err)
	}
	return obs
}

func submitCardRevisionViaStore(t *testing.T, env *mcpTestEnv, worktreePath string, card domain.RequestCard, content, commitMsg string, resubmit bool) (string, *store.ACPAssignment) {
	t.Helper()
	devClaim, err := env.store.ClaimACP(t.Context(), env.projectID)
	if err != nil || devClaim == nil || devClaim.Participant != card.ID {
		t.Fatalf("expected developer claim for card %s, got %+v err=%v", card.ID, devClaim, err)
	}
	if err := env.store.StartACPPrompt(t.Context(), devClaim, "dev-"+commitMsg, "dev-k"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(worktreePath, "cardA.txt"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	runMCPGit(t, worktreePath, "add", "cardA.txt")
	runMCPGit(t, worktreePath, "commit", "-m", commitMsg)
	rev := runMCPGit(t, worktreePath, "rev-parse", "HEAD")
	if !resubmit {
		if _, err := env.store.MutateRequest(t.Context(), store.RequestTarget{Action: "move", Actor: card.ID, RequestID: env.requestID, CardID: card.ID, Claim: devClaim.Claim}, uuid.NewV4().String(), store.RequestInput{
			State: "development", ExpectedVersion: card.Version,
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := env.store.MutateRequest(t.Context(), store.RequestTarget{Action: "move", Actor: card.ID, RequestID: env.requestID, CardID: card.ID, Claim: devClaim.Claim}, uuid.NewV4().String(), store.RequestInput{
			State: "review", ExpectedVersion: card.Version + 1, Revision: rev,
		}); err != nil {
			t.Fatal(err)
		}
	} else {
		if _, err := env.store.MutateRequest(t.Context(), store.RequestTarget{Action: "move", Actor: card.ID, RequestID: env.requestID, CardID: card.ID, Claim: devClaim.Claim}, uuid.NewV4().String(), store.RequestInput{
			State: "review", ReviewAction: domain.CardReviewActionResubmit, ExpectedVersion: card.Version, Revision: rev,
		}); err != nil {
			t.Fatal(err)
		}
	}
	return rev, devClaim
}

func assertDeveloperMCPCloseForbidden(t *testing.T, env *mcpTestEnv, cardID string, devClaim *store.ACPAssignment, rev string) {
	t.Helper()
	devGrantFile := filepath.Join(env.grantDir, devClaim.Claim+".grant")
	devCred := app.NewClaimCredential(env.ownerToken, env.instance, env.requestID, cardID, devClaim.Claim)
	devRec := env.record
	devCred.Daemon = &devRec
	rawDevGrant, err := json.Marshal(devCred)
	if err != nil || local.WritePrivateFile(devGrantFile, rawDevGrant, false) != nil {
		t.Fatalf("write dev grant: %v", err)
	}
	devClient, parsedDevGrant, err := newMCPClaimClient(env.endpoint, devGrantFile)
	if err != nil {
		t.Fatalf("newMCPClaimClient: %v", err)
	}
	defer closeResultClient(devClient)
	closeResp, _, _ := handleMCPSingleMessage(devClient, parsedDevGrant, nil, []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"artel_close","arguments":{"revision":"`+rev+`","verification":"v","summary":"s"}}}`))
	rawCloseResp, _ := json.Marshal(closeResp)
	if !strings.Contains(string(rawCloseResp), `\"code\":\"forbidden\"`) || !strings.Contains(string(rawCloseResp), `"isError":true`) {
		t.Fatalf("developer MCP call to artel_close must be forbidden, got %s", rawCloseResp)
	}
}

func assertCoordMCPTurnObs(t *testing.T, label string, obs acp.TurnObservation, wantReused bool) {
	t.Helper()
	if obs.SessionReused != wantReused || !obs.MCPAttached || obs.PermissionApprovals < 1 || obs.PermissionDenials != 0 {
		t.Fatalf("%s unexpected obs: %+v", label, obs)
	}
}

func TestCodexCoordinatorMCPResubmitAdvancesDependentCard(t *testing.T) {
	env := newMCPTestEnv(t)
	artelctlBin, coordProf := prepareCodexMCPCoordProfile(t)

	// Turn 1 (session/new): coordinator starts request and creates Card A + dependent Card B via MCP.
	assertCoordMCPTurnObs(t, "turn 1", runCodexMCPCoordTurn(t, env, artelctlBin, coordProf, "create_cards", ""), false)
	cards1 := mustReadCodexMCPCards(t, env.store, env.requestID)
	if len(cards1) != 2 {
		t.Fatalf("expected 2 cards after turn 1, got %+v", cards1)
	}
	cardA, cardB := cards1[0], cards1[1]

	verified, err := env.workspaces.Prepare(t.Context(), env.requestID, env.repo)
	if err != nil {
		t.Fatalf("workspaces.Prepare: %v", err)
	}
	rev1, devClaim1 := submitCardRevisionViaStore(t, env, verified.Binding.WorktreePath, cardA, "v1\n", "card A v1", false)
	if err := env.store.FinishACPWithObservation(t.Context(), devClaim1, "", store.ACPTurnFinish{ChannelState: store.ACPChannelReached, APICalls: 2}); err != nil {
		t.Fatal(err)
	}

	// Turn 2 (resumed session/load): coordinator reads state and sends rework on Card A via MCP.
	assertCoordMCPTurnObs(t, "turn 2", runCodexMCPCoordTurn(t, env, artelctlBin, coordProf, "rework_first", "codex-mcp-sess-1"), true)
	cards2 := mustReadCodexMCPCards(t, env.store, env.requestID)
	if cards2[0].ReviewStatus != domain.CardReviewStatusReworkRequested {
		t.Fatalf("expected card A in rework_requested after turn 2, got %+v", cards2[0])
	}

	// Developer resubmits Card A (v+1) and cannot invoke coordinator-only artel_close.
	_, devClaim2 := submitCardRevisionViaStore(t, env, verified.Binding.WorktreePath, cards2[0], "v2\n", "card A v2", true)
	assertDeveloperMCPCloseForbidden(t, env, cardA.ID, devClaim2, rev1)
	if err := env.store.FinishACPWithObservation(t.Context(), devClaim2, "", store.ACPTurnFinish{ChannelState: store.ACPChannelReached, APICalls: 1}); err != nil {
		t.Fatal(err)
	}

	// Turn 3 (resumed session/load after resubmit): coordinator reads state and accepts Card A via MCP.
	assertCoordMCPTurnObs(t, "turn 3", runCodexMCPCoordTurn(t, env, artelctlBin, coordProf, "accept_first", "codex-mcp-sess-1"), true)
	cards3 := mustReadCodexMCPCards(t, env.store, env.requestID)
	if cards3[0].ReviewStatus != domain.CardReviewStatusAccepted || cards3[1].DependenciesReady == nil || !*cards3[1].DependenciesReady {
		t.Fatalf("expected card A accepted and dependent card B ready, got %+v", cards3)
	}
	nextClaim, err := env.store.ClaimACP(t.Context(), env.projectID)
	if err != nil || nextClaim == nil || nextClaim.Participant != cardB.ID {
		t.Fatalf("expected dependent card B (%s) to advance and be claimed, got %+v err=%v", cardB.ID, nextClaim, err)
	}
}

func mustReadCodexMCPCards(t *testing.T, s *store.Store, reqID string) []domain.RequestCard {
	t.Helper()
	raw, err := s.ReadRequest(t.Context(), store.RequestTarget{Action: "cards", Actor: domain.RequestOwner, RequestID: reqID}, store.RequestQuery{})
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(raw)
	if err != nil {
		t.Fatal(err)
	}
	var resp struct {
		Items []domain.RequestCard `json:"items"`
	}
	if err := json.Unmarshal(b, &resp); err != nil {
		t.Fatal(err)
	}
	return resp.Items
}

func writeFakeCodexACPWithRealMCP(t *testing.T, dst string) {
	t.Helper()
	script := `#!/usr/bin/env python3
import json, subprocess, sys

def send(obj):
    sys.stdout.write(json.dumps(obj) + "\n")
    sys.stdout.flush()

mcp_proc = None
mcp_seq = 0
active_sess = "codex-mcp-sess-1"
perm_seq = 500

def start_mcp(servers):
    global mcp_proc
    if mcp_proc is not None:
        mcp_proc.terminate()
        mcp_proc = None
    for srv in servers:
        if srv.get("name") == "artel":
            mcp_proc = subprocess.Popen(
                [srv["command"], *srv.get("args", [])],
                stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True
            )
            mcp_call("initialize", {"protocolVersion": "2025-11-25", "capabilities": {}, "clientInfo": {"name": "codex-acp", "version": "2.13.0"}})
            mcp_call("tools/list", {})
            return

def mcp_call(method, params):
    global mcp_seq
    mcp_seq += 1
    mcp_proc.stdin.write(json.dumps({"jsonrpc": "2.0", "id": mcp_seq, "method": method, "params": params}) + "\n")
    mcp_proc.stdin.flush()
    line = mcp_proc.stdout.readline()
    return json.loads(line)

def call_artel_tool(tool_name, arguments):
    global perm_seq
    perm_seq += 1
    call_id = f"mcp-call-{perm_seq}"
    send({"jsonrpc": "2.0", "method": "session/update", "params": {"sessionId": active_sess, "update": {
        "sessionUpdate": "tool_call", "toolCallId": call_id, "kind": "execute",
        "title": f"artel: {tool_name}", "status": "in_progress",
        "rawInput": {"server": "artel", "tool": tool_name, "arguments": arguments}}}})
    send({"jsonrpc": "2.0", "id": perm_seq, "method": "session/request_permission", "params": {
        "sessionId": active_sess,
        "toolCall": {"toolCallId": call_id, "kind": "execute", "status": "pending"},
        "options": [
            {"optionId": "allow_once", "name": "Allow", "kind": "allow_once"},
            {"optionId": "cancel", "name": "Cancel", "kind": "reject_once"}
        ]}})
    perm_resp = json.loads(sys.stdin.readline().strip())
    outcome = perm_resp.get("result", {}).get("outcome", {})
    if outcome.get("outcome") != "selected" or outcome.get("optionId") != "allow_once":
        raise RuntimeError(f"permission denied for {tool_name}: {perm_resp}")
    res = mcp_call("tools/call", {"name": tool_name, "arguments": arguments})
    send({"jsonrpc": "2.0", "method": "session/update", "params": {"sessionId": active_sess, "update": {
        "sessionUpdate": "tool_call_update", "toolCallId": call_id, "status": "completed"}}})
    content = res.get("result", {}).get("content", [{}])[0].get("text", "{}")
    return json.loads(content)

try:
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
            send({"jsonrpc": "2.0", "id": mid, "result": {"protocolVersion": 1,
                  "agentInfo": {"name": "@agentclientprotocol/codex-acp", "version": "2.13.0"},
                  "agentCapabilities": {"loadSession": True}}})
        elif m == "session/new":
            start_mcp(msg["params"].get("mcpServers", []))
            send({"jsonrpc": "2.0", "id": mid, "result": {"sessionId": active_sess,
                  "configOptions": [{"id": "model", "name": "Model", "category": "model", "type": "select",
                                     "currentValue": "gpt-5", "options": [{"value": "gpt-5", "name": "gpt-5"}]}]}})
        elif m == "session/load":
            active_sess = msg["params"]["sessionId"]
            start_mcp(msg["params"].get("mcpServers", []))
            send({"jsonrpc": "2.0", "id": mid, "result": {
                "configOptions": [{"id": "model", "name": "Model", "category": "model", "type": "select",
                                   "currentValue": "gpt-5", "options": [{"value": "gpt-5", "name": "gpt-5"}]}]}})
        elif m == "session/set_config_option":
            send({"jsonrpc": "2.0", "id": mid, "result": {
                "configOptions": [{"id": "model", "name": "Model", "category": "model", "type": "select",
                                   "currentValue": "gpt-5", "options": [{"value": "gpt-5", "name": "gpt-5"}]}]}})
        elif m == "session/prompt":
            prompt_text = msg["params"]["prompt"][0]["text"]
            call_artel_tool("artel_show", {})
            cards_resp = call_artel_tool("artel_cards", {})
            call_artel_tool("artel_channel", {})
            if "STEP:create_cards" in prompt_text:
                call_artel_tool("artel_start", {})
                c1 = call_artel_tool("artel_add_card", {"title": "Card A"})
                call_artel_tool("artel_add_card", {"title": "Card B", "depends_on": [c1["id"]]})
            elif "STEP:rework_first" in prompt_text:
                c1 = cards_resp["items"][0]
                call_artel_tool("artel_move", {"card": c1["id"], "state": c1["state"], "review_action": "rework",
                                               "expected_version": c1["version"], "reason": "Fix edge case"})
            elif "STEP:accept_first" in prompt_text:
                c1 = cards_resp["items"][0]
                call_artel_tool("artel_move", {"card": c1["id"], "state": c1["state"], "review_action": "accept",
                                               "expected_version": c1["version"], "reason": "Verified resubmitted commit"})
            send({"jsonrpc": "2.0", "id": mid, "result": {"stopReason": "end_turn"}})
finally:
    if mcp_proc is not None:
        mcp_proc.terminate()
`
	if err := os.WriteFile(dst, []byte(script), 0o700); err != nil { // #nosec G306 -- test executable
		t.Fatal(err)
	}
}
