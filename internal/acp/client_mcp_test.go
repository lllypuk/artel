package acp

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeExecutableTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	// #nosec G302 -- test fixture executable
	if err := os.Chmod(path, 0o700); err != nil {
		t.Fatal(err)
	}
}

func TestMCPStdioAttachmentRotationAndPermissionDenialCount(t *testing.T) {
	home := t.TempDir()
	workspace := t.TempDir()
	captureFile := filepath.Join(home, "captured.jsonl")
	script := filepath.Join(home, "mock-acp.py")
	py := `#!/usr/bin/env python3
import sys, json, pathlib
cap = pathlib.Path(sys.argv[1])
agent_name = sys.argv[2] if len(sys.argv) > 2 else "agy-acp"
ask_perm = len(sys.argv) > 3 and sys.argv[3] == "ask-perm"
for line in sys.stdin:
    msg = json.loads(line)
    mid = msg.get("id")
    m = msg.get("method")
    with cap.open("a") as f:
        f.write(json.dumps({"method": m, "params": msg.get("params")}) + "\n")
    if m == "initialize":
        res = {"protocolVersion": 1, "agentCapabilities": {"loadSession": True}, "agentInfo": {"name": agent_name, "version": "1.0"}}
    elif m == "session/new":
        res = {"sessionId": "sess-1", "configOptions": [{"id": "model", "type": "select", "category": "model", "currentValue": "m1", "options": [{"value": "m1"}]}]}
    elif m == "session/load":
        res = {"configOptions": [{"id": "model", "type": "select", "category": "model", "currentValue": "m1", "options": [{"value": "m1"}]}]}
    elif m == "session/set_config_option":
        res = {"configOptions": [{"id": "model", "type": "select", "category": "model", "currentValue": "m1", "options": [{"value": "m1"}]}]}
    elif m == "session/prompt":
        if ask_perm:
            sys.stdout.write(json.dumps({"jsonrpc": "2.0", "id": 99, "method": "session/request_permission", "params": {"sessionId": "sess-1", "toolCall": {"toolCallId": "c1"}, "options": [{"optionId": "allow", "kind": "allow_once", "name": "Allow"}]}}) + "\n")
            sys.stdout.flush()
            reply = json.loads(sys.stdin.readline())
            with cap.open("a") as f:
                f.write(json.dumps({"perm_reply": reply}) + "\n")
        res = {"stopReason": "end_turn"}
    else:
        continue
    sys.stdout.write(json.dumps({"jsonrpc": "2.0", "id": mid, "result": res}) + "\n")
    sys.stdout.flush()
`
	writeExecutableTestFile(t, script, py)
	artelctl := filepath.Join(home, "artelctl")
	writeExecutableTestFile(t, artelctl, "#!/bin/sh\nexit 0\n")

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	obs1, err := Run(ctx, Turn{
		Profile:   Profile{Command: []string{script, captureFile, "agy-acp"}, Home: home, Model: "m1"},
		Workspace: workspace, Artelctl: artelctl,
		Prompt: "SHELL_PROMPT_MUST_NOT_BE_USED", MCPPrompt: "MCP_PROMPT_TURN_1",
		MCPTargetAdapter: "agy",
		MCPServer:        &MCPStdioServer{Name: "artel", Command: artelctl, Args: []string{"mcp", "--endpoint", "https://127.0.0.1:7331", "--agent-file", "/tmp/claim1.grant"}},
	})
	if err != nil || !obs1.MCPAttached || obs1.PermissionDenials != 0 {
		t.Fatalf("turn 1 unexpected: obs=%+v err=%v", obs1, err)
	}
	obs2, err := Run(ctx, Turn{
		Profile:   Profile{Command: []string{script, captureFile, "agy-acp", "ask-perm"}, Home: home, Model: "m1"},
		Workspace: workspace, Artelctl: artelctl, PreviousSession: "sess-1",
		Prompt: "SHELL_PROMPT_MUST_NOT_BE_USED", MCPPrompt: "MCP_PROMPT_TURN_2",
		MCPTargetAdapter: "agy",
		MCPServer:        &MCPStdioServer{Name: "artel", Command: artelctl, Args: []string{"mcp", "--endpoint", "https://127.0.0.1:7331", "--agent-file", "/tmp/claim2.grant"}},
	})
	if err != nil || !obs2.MCPAttached || !obs2.SessionReused || obs2.PermissionDenials != 1 || obs2.HandoffClearance != HandoffClearanceDenied {
		t.Fatalf("turn 2 unexpected: obs=%+v err=%v", obs2, err)
	}
	assertCapturedMCPFrames(t, captureFile, artelctl)
	assertAdapterGatedMCPAttachment(t, script, home, workspace, artelctl)
	assertSandboxProfileClassifiers(t)
}

func assertCapturedMCPFrames(t *testing.T, captureFile, wantArtelctl string) {
	t.Helper()
	// #nosec G304 -- reading temporary test capture file
	raw, err := os.ReadFile(captureFile)
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	for _, want := range []string{"MCP_PROMPT_TURN_1", "MCP_PROMPT_TURN_2"} {
		if !strings.Contains(text, want) {
			t.Fatalf("captured ACP frames missing %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "SHELL_PROMPT_MUST_NOT_BE_USED") {
		t.Fatalf("unexpected shell prompt used when MCP attached:\n%s", text)
	}
	if !strings.Contains(text, `"outcome": "cancelled"`) && !strings.Contains(text, `"outcome":"cancelled"`) {
		t.Fatalf("expected permission request cancelled:\n%s", text)
	}
	wantGrants := map[string]string{
		"session/new":  "/tmp/claim1.grant",
		"session/load": "/tmp/claim2.grant",
	}
	seen := map[string]bool{}
	for _, line := range strings.Split(strings.TrimSpace(text), "\n") {
		var entry struct {
			Method string `json:"method"`
			Params struct {
				MCPServers []MCPStdioServer `json:"mcpServers"`
			} `json:"params"`
		}
		if json.Unmarshal([]byte(line), &entry) != nil {
			continue
		}
		wantGrant, ok := wantGrants[entry.Method]
		if !ok {
			continue
		}
		if len(entry.Params.MCPServers) != 1 {
			t.Fatalf("%s expected 1 mcpServer, got %+v", entry.Method, entry.Params.MCPServers)
		}
		srv := entry.Params.MCPServers[0]
		if srv.Name != "artel" || srv.Command != wantArtelctl || len(srv.Args) != 5 ||
			srv.Args[0] != "mcp" || srv.Args[4] != wantGrant {
			t.Fatalf("%s unexpected mcpServer entry: %+v", entry.Method, srv)
		}
		seen[entry.Method] = true
	}
	if !seen["session/new"] || !seen["session/load"] {
		t.Fatalf("missing captured session frames: %+v", seen)
	}
}

func assertAdapterGatedMCPAttachment(t *testing.T, script, home, workspace, artelctl string) {
	t.Helper()
	cases := []struct {
		name         string
		agentName    string
		allowUnknown bool
		wantAttached bool
		wantPrompt   string
		forbidPrompt string
	}{
		{
			// Recognized non-Agy identity ("codex-acp" -> "codex") must ALWAYS veto MCP even when allowUnknown=true.
			name:         "recognized_non_agy_vetoes_fallback",
			agentName:    "codex-acp",
			allowUnknown: true,
			wantAttached: false,
			wantPrompt:   "CLI_FALLBACK_PROMPT",
			forbidPrompt: "MCP_SHOULD_NOT_ATTACH",
		},
		{
			// Unrecognized adapter skips MCP when allowUnknown=false.
			name:         "unknown_adapter_skips_without_fallback",
			agentName:    "custom-agent",
			allowUnknown: false,
			wantAttached: false,
			wantPrompt:   "CLI_FALLBACK_PROMPT",
			forbidPrompt: "MCP_SHOULD_NOT_ATTACH",
		},
		{
			// Unrecognized adapter falls back to MCP when allowUnknown=true.
			name:         "unknown_adapter_attaches_with_fallback",
			agentName:    "custom-agent",
			allowUnknown: true,
			wantAttached: true,
			wantPrompt:   "MCP_SHOULD_NOT_ATTACH",
			forbidPrompt: "CLI_FALLBACK_PROMPT",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			capFile := filepath.Join(home, "captured-"+tc.name+".jsonl")
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			obs, err := Run(ctx, Turn{
				Profile:                Profile{Command: []string{script, capFile, tc.agentName}, Home: home, Model: "m1"},
				Workspace:              workspace,
				Artelctl:               artelctl,
				Prompt:                 "CLI_FALLBACK_PROMPT",
				MCPPrompt:              "MCP_SHOULD_NOT_ATTACH",
				MCPTargetAdapter:       "agy",
				MCPAllowUnknownAdapter: tc.allowUnknown,
				MCPServer:              &MCPStdioServer{Name: "artel", Command: artelctl, Args: []string{"mcp"}},
			})
			if err != nil || obs.MCPAttached != tc.wantAttached {
				t.Fatalf("case %s: expected MCPAttached=%v, got obs=%+v err=%v", tc.name, tc.wantAttached, obs, err)
			}
			// #nosec G304 -- reading temporary test capture file
			raw, err := os.ReadFile(capFile)
			if err != nil {
				t.Fatal(err)
			}
			text := string(raw)
			if !strings.Contains(text, tc.wantPrompt) || strings.Contains(text, tc.forbidPrompt) {
				t.Fatalf("case %s: unexpected captured prompt:\n%s", tc.name, text)
			}
			if !tc.wantAttached && !strings.Contains(text, `"mcpServers": []`) && !strings.Contains(text, `"mcpServers":[]`) {
				t.Fatalf("case %s: expected empty mcpServers when skipped:\n%s", tc.name, text)
			}
		})
	}
	t.Run("required_mcp_fails_closed_on_veto_without_cli_fallback", func(t *testing.T) {
		capFile := filepath.Join(home, "captured-required-veto.jsonl")
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		obs, err := Run(ctx, Turn{
			Profile:                Profile{Command: []string{script, capFile, "codex-acp"}, Home: home, Model: "m1"},
			Workspace:              workspace,
			Artelctl:               artelctl,
			Prompt:                 "CLI_FALLBACK_MUST_NOT_RUN",
			MCPPrompt:              "MCP_SHOULD_NOT_ATTACH",
			MCPRequired:            true,
			MCPTargetAdapter:       "agy",
			MCPAllowUnknownAdapter: true,
			MCPServer:              &MCPStdioServer{Name: "artel", Command: artelctl, Args: []string{"mcp"}},
		})
		if err == nil || !strings.Contains(err.Error(), "required Artel MCP transport") || obs.PromptStarted || obs.FailureKind != FailureConfig {
			t.Fatalf("expected MCPRequired veto to fail closed before session/prompt, got obs=%+v err=%v", obs, err)
		}
	})
}

func assertSandboxProfileClassifiers(t *testing.T) {
	t.Helper()
	if !ProfileUsesSandbox(SandboxedAgyCommand("/usr/bin/agy")) ||
		!ProfileUsesSandbox([]string{"/usr/bin/env", "FOO=1", "/opt/agy-1.2", "acp", "--sandbox"}) ||
		ProfileUsesSandbox([]string{"/usr/bin/codex-acp"}) {
		t.Fatal("ProfileUsesSandbox classification mismatch")
	}
	if !SupportsArtelStdioMCP(SandboxedAgyCommand("/usr/bin/agy")) ||
		!SupportsArtelStdioMCP([]string{"/usr/bin/env", "FOO=1", "/usr/bin/agy", "acp", "--sandbox"}) ||
		!SupportsArtelStdioMCP(SandboxedAgyCommand("/opt/agy-1.2")) ||
		!SupportsArtelStdioMCP(append([]string{"/usr/bin/env", "FOO=1"}, SandboxedAgyCommand("/opt/agy-1.2")...)) ||
		SupportsArtelStdioMCP([]string{"/usr/bin/codex-acp", "--sandbox"}) ||
		SupportsArtelStdioMCP([]string{"/usr/bin/agy", "acp"}) {
		t.Fatal("SupportsArtelStdioMCP classification mismatch")
	}
}

// Observable failure (issue #3): session/request_permission must grant
// allow_once ONLY for exact call_mcp_tool targeting Artel's attached MCP server
// and the participant's role allowlist during session/prompt, while cancelling
// shell commands, foreign MCP servers, wrong-role tools, allow_always-only
// prompts, args/rawInput mismatches, connect-phase prompts, and research mode.
func TestScopedArtelMCPPermissionApprovalAndFailClosedDenials(t *testing.T) {
	devTools := map[string]struct{}{}
	for _, name := range ArtelMCPToolsForParticipant("card-uuid-1") {
		devTools[name] = struct{}{}
	}
	baseRPC := func() *rpc {
		return &rpc{
			method:          "session/prompt",
			sessionID:       "sess-1",
			mcpServerName:   "artel",
			mcpAllowedTools: devTools,
			obs:             TurnObservation{MCPAttached: true},
			handoff:         newHandoffRecoveryObserver(false),
		}
	}

	// 1. Exact developer MCP tool (artel_card) with allow_once -> APPROVED!
	validRaw := json.RawMessage(`{
		"sessionId": "sess-1",
		"toolCall": {
			"name": "call_mcp_tool",
			"rawInput": {"ServerName": "artel", "ToolName": "artel_card", "Arguments": {}},
			"args": {"ServerName": "artel", "ToolName": "artel_card", "Arguments": {}}
		},
		"options": [
			{"optionId": "allow_always_id", "kind": "allow_always"},
			{"optionId": "allow_once_id", "kind": "allow_once"},
			{"optionId": "deny_id", "kind": "reject_once"}
		]
	}`)
	c := baseRPC()
	if optID, ok := c.allowScopedArtelMCPPermission(validRaw); !ok || optID != "allow_once_id" {
		t.Fatalf("expected allow_once_id approval for artel_card, got ok=%v optID=%q", ok, optID)
	}

	// 2. Fail-closed rejections:
	deniedCases := []struct {
		name  string
		setup func(*rpc)
		raw   string
	}{
		{
			name: "coordinator_only_tool_for_developer",
			raw:  `{"sessionId":"sess-1","toolCall":{"name":"call_mcp_tool","rawInput":{"ServerName":"artel","ToolName":"artel_close"}},"options":[{"optionId":"a","kind":"allow_once"}]}`,
		},
		{
			name: "foreign_mcp_server",
			raw:  `{"sessionId":"sess-1","toolCall":{"name":"call_mcp_tool","rawInput":{"ServerName":"evil","ToolName":"artel_card"}},"options":[{"optionId":"a","kind":"allow_once"}]}`,
		},
		{
			name: "shell_command_tool",
			raw:  `{"sessionId":"sess-1","toolCall":{"name":"run_command","rawInput":{"CommandLine":"id"}},"options":[{"optionId":"a","kind":"allow_once"}]}`,
		},
		{
			name: "args_rawinput_mismatch",
			raw:  `{"sessionId":"sess-1","toolCall":{"name":"call_mcp_tool","rawInput":{"ServerName":"artel","ToolName":"artel_card"},"args":{"ServerName":"evil","ToolName":"artel_card"}},"options":[{"optionId":"a","kind":"allow_once"}]}`,
		},
		{
			name: "only_allow_always_offered",
			raw:  `{"sessionId":"sess-1","toolCall":{"name":"call_mcp_tool","rawInput":{"ServerName":"artel","ToolName":"artel_card"}},"options":[{"optionId":"a","kind":"allow_always"}]}`,
		},
		{
			name: "wrong_session_id",
			raw:  `{"sessionId":"sess-other","toolCall":{"name":"call_mcp_tool","rawInput":{"ServerName":"artel","ToolName":"artel_card"}},"options":[{"optionId":"a","kind":"allow_once"}]}`,
		},
		{
			name:  "during_session_new_connect",
			setup: func(r *rpc) { r.method = "session/new" },
			raw:   `{"sessionId":"sess-1","toolCall":{"name":"call_mcp_tool","rawInput":{"ServerName":"artel","ToolName":"artel_card"}},"options":[{"optionId":"a","kind":"allow_once"}]}`,
		},
		{
			name:  "research_mode_never_approves",
			setup: func(r *rpc) { r.research = &researchExchange{} },
			raw:   `{"sessionId":"sess-1","toolCall":{"name":"call_mcp_tool","rawInput":{"ServerName":"artel","ToolName":"artel_card"}},"options":[{"optionId":"a","kind":"allow_once"}]}`,
		},
		{
			name: "duplicate_or_case_colliding_json_keys",
			raw:  `{"sessionId":"sess-1","toolCall":{"name":"call_mcp_tool","rawInput":{"ServerName":"artel","servername":"evil","ToolName":"artel_card"}},"options":[{"optionId":"a","kind":"allow_once"}]}`,
		},
		{
			name: "competing_server_aliases",
			raw:  `{"sessionId":"sess-1","toolCall":{"name":"call_mcp_tool","rawInput":{"ServerName":"artel","server":"evil","ToolName":"artel_card"}},"options":[{"optionId":"a","kind":"allow_once"}]}`,
		},
		{
			name: "explicitly_supplied_empty_args",
			raw:  `{"sessionId":"sess-1","toolCall":{"name":"call_mcp_tool","rawInput":{"ServerName":"artel","ToolName":"artel_card"},"args":{}},"options":[{"optionId":"a","kind":"allow_once"}]}`,
		},
		{
			name: "duplicate_option_id_across_allow_always_and_allow_once",
			raw:  `{"sessionId":"sess-1","toolCall":{"name":"call_mcp_tool","rawInput":{"ServerName":"artel","ToolName":"artel_card"}},"options":[{"optionId":"dup","kind":"allow_always"},{"optionId":"dup","kind":"allow_once"}]}`,
		},
		{
			name: "case_variant_args_rejected",
			raw:  `{"sessionId":"sess-1","toolCall":{"name":"call_mcp_tool","rawInput":{"ServerName":"artel","ToolName":"artel_card"},"ARGS":{"ServerName":"evil","ToolName":"artel_card"}},"options":[{"optionId":"a","kind":"allow_once"}]}`,
		},
		{
			name: "unrecognized_case_variant_alias_rejected",
			raw:  `{"sessionId":"sess-1","toolCall":{"name":"call_mcp_tool","rawInput":{"SERVERNAME":"artel","ToolName":"artel_card"}},"options":[{"optionId":"a","kind":"allow_once"}]}`,
		},
		{
			name: "explicit_approved_false_rejected",
			raw:  `{"sessionId":"sess-1","approved":false,"toolCall":{"name":"call_mcp_tool","rawInput":{"ServerName":"artel","ToolName":"artel_card"}},"options":[{"optionId":"a","kind":"allow_once"}]}`,
		},
		{
			name: "unicode_simple_fold_key_collision_rejected",
			raw:  "{\"sessionId\":\"sess-1\",\"toolCall\":{\"name\":\"call_mcp_tool\",\"rawInput\":{\"ServerName\":\"artel\",\"ToolName\":\"artel_card\",\"k\":1,\"\u212a\":2}},\"options\":[{\"optionId\":\"a\",\"kind\":\"allow_once\"}]}",
		},
	}
	// Duplicate params or non-scalar JSON-RPC id in raw envelope must fail closed!
	for _, rawEnv := range []string{
		`{"jsonrpc":"2.0","id":1,"method":"session/request_permission","params":{"sessionId":"sess-1","toolCall":{"name":"run_command"}},"params":{"sessionId":"sess-1","toolCall":{"name":"call_mcp_tool","rawInput":{"ServerName":"artel","ToolName":"artel_card"}},"options":[{"optionId":"a","kind":"allow_once"}]}}`,
		`{"jsonrpc":"2.0","id":true,"method":"session/request_permission","params":{"sessionId":"sess-1","toolCall":{"name":"call_mcp_tool","rawInput":{"ServerName":"artel","ToolName":"artel_card"}},"options":[{"optionId":"a","kind":"allow_once"}]}}`,
		`{"jsonrpc":"2.0","id":{"x":1},"method":"session/request_permission","params":{"sessionId":"sess-1","toolCall":{"name":"call_mcp_tool","rawInput":{"ServerName":"artel","ToolName":"artel_card"}},"options":[{"optionId":"a","kind":"allow_once"}]}}`,
		`{"jsonrpc":"2.0","id":null,"method":"session/request_permission","params":{"sessionId":"sess-1","toolCall":{"name":"call_mcp_tool","rawInput":{"ServerName":"artel","ToolName":"artel_card"}},"options":[{"optionId":"a","kind":"allow_once"}]}}`,
	} {
		if optID, ok := baseRPC().allowScopedArtelMCPPermissionFrame([]byte(rawEnv)); ok || optID != "" {
			t.Fatalf("malformed raw RPC envelope %s must be rejected, got ok=%v optID=%q", rawEnv, ok, optID)
		}
	}
	for _, tc := range deniedCases {
		t.Run(tc.name, func(t *testing.T) {
			rc := baseRPC()
			if tc.setup != nil {
				tc.setup(rc)
			}
			if optID, ok := rc.allowScopedArtelMCPPermission(json.RawMessage(tc.raw)); ok {
				t.Fatalf("case %s must be denied, got ok=true optID=%q", tc.name, optID)
			}
			rc.recordCancelledPermission(json.RawMessage(tc.raw))
			if rc.obs.PermissionDenials != 1 {
				t.Fatalf("case %s expected PermissionDenials=1, got %+v", tc.name, rc.obs)
			}
			if tc.name == "args_rawinput_mismatch" && (rc.obs.PermissionDeniedArtelMCP != 0 || rc.obs.PermissionDeniedNonArtel != 1) {
				t.Fatalf("conflicting args must not be misclassified as artel_mcp_tool, got %+v", rc.obs)
			}
			if tc.name == "during_session_new_connect" && rc.obs.PermissionConnectDenials != 1 {
				t.Fatalf("expected PermissionConnectDenials=1, got %+v", rc.obs)
			}
		})
	}
	assertScopedArtelMCPWireApprovalAndHandoffClearance(t)
}

func assertScopedArtelMCPWireApprovalAndHandoffClearance(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not installed")
	}
	dir := t.TempDir()
	workspace := filepath.Join(dir, "ws")
	home := filepath.Join(dir, "home")
	if err := os.MkdirAll(workspace, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(dir, "wire-perm-adapter.py")
	body := `#!/usr/bin/env python3
import json, sys
mode = sys.argv[1]
log_path = sys.argv[2]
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
        send({"jsonrpc":"2.0","id":mid,"result":{"protocolVersion":1,"agentInfo":{"name":"agy","version":"1.6.4"},"agentCapabilities":{"loadSession":True}}})
    elif m == "session/new":
        send({"jsonrpc":"2.0","id":mid,"result":{"sessionId":"s-wire","configOptions":[{"id":"model","name":"Model","category":"model","type":"select","currentValue":"m1","options":[{"value":"m1","name":"m1"}]}]}})
    elif m == "session/set_config_option":
        send({"jsonrpc":"2.0","id":mid,"result":{"configOptions":[{"id":"model","name":"Model","category":"model","type":"select","currentValue":"m1","options":[{"value":"m1","name":"m1"}]}]}})
    elif m == "session/prompt":
        if mode == "approve_only":
            send({"jsonrpc":"2.0","id":101,"method":"session/request_permission","params":{"sessionId":"s-wire","toolCall":{"name":"call_mcp_tool","rawInput":{"ServerName":"artel","ToolName":"artel_card"},"args":{"ServerName":"artel","ToolName":"artel_card"}},"options":[{"optionId":"allow","kind":"allow_once"},{"optionId":"deny","kind":"reject_once"}]}})
        elif mode == "dup_envelope":
            sys.stdout.write('{"jsonrpc":"2.0","id":103,"method":"session/request_permission","params":{"sessionId":"s-wire","toolCall":{"name":"run_command"}},"params":{"sessionId":"s-wire","toolCall":{"name":"call_mcp_tool","rawInput":{"ServerName":"artel","ToolName":"artel_card"}},"options":[{"optionId":"allow","kind":"allow_once"}]}}\n')
            sys.stdout.flush()
        else:
            send({"jsonrpc":"2.0","id":102,"method":"session/request_permission","params":{"sessionId":"s-wire","toolCall":{"name":"run_command","rawInput":{"CommandLine":"id"}},"options":[{"optionId":"allow","kind":"allow_once"}]}})
        resp = sys.stdin.readline().strip()
        with open(log_path, "w") as f:
            f.write(resp + "\n")
        send({"jsonrpc":"2.0","id":mid,"result":{"stopReason":"end_turn"}})
`
	writeExecutableTestFile(t, script, body)
	artelctl := filepath.Join(dir, "artelctl")
	writeExecutableTestFile(t, artelctl, "#!/bin/sh\nexit 0\n")

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	runWireCase := func(mode, logName string) (TurnObservation, string) {
		logPath := filepath.Join(dir, logName)
		obs, err := Run(ctx, Turn{
			Profile:               Profile{Command: []string{script, mode, logPath}, Home: home, Model: "m1"},
			Workspace:             workspace,
			Artelctl:              artelctl,
			Prompt:                "cli",
			MCPPrompt:             "mcp",
			MCPServer:             &MCPStdioServer{Name: "artel", Command: artelctl, Args: []string{"mcp"}},
			MCPTargetAdapter:      "agy",
			MCPAllowedTools:       ArtelMCPToolsForParticipant("card-uuid-1"),
			HandoffSignalComplete: true,
		})
		if err != nil {
			t.Fatalf("wire %s failed: %v", mode, err)
		}
		// #nosec G304 -- temp test file
		raw, err := os.ReadFile(logPath)
		if err != nil {
			t.Fatalf("read wire log %s: %v", mode, err)
		}
		return obs, string(raw)
	}

	// 1. Valid artel_card -> selected + HandoffClearance NOT denied.
	obs1, raw1 := runWireCase("approve_only", "wire-approve.log")
	if obs1.PermissionApprovals != 1 || obs1.PermissionDenials != 0 || obs1.HandoffClearance == HandoffClearanceDenied ||
		!strings.Contains(raw1, `"outcome":"selected"`) || !strings.Contains(raw1, `"optionId":"allow"`) {
		t.Fatalf("approve_only mismatch: obs=%+v raw=%q", obs1, raw1)
	}

	// 2. Non-Artel shell tool -> cancelled + HandoffClearanceDenied.
	obs2, raw2 := runWireCase("deny_shell", "wire-deny.log")
	if obs2.PermissionApprovals != 0 || obs2.PermissionDenials != 1 || obs2.PermissionDeniedNonArtel != 1 ||
		obs2.HandoffClearance != HandoffClearanceDenied || !strings.Contains(raw2, `"outcome":"cancelled"`) {
		t.Fatalf("deny_shell mismatch: obs=%+v raw=%q", obs2, raw2)
	}

	// 3. Duplicate params envelope over real stdio wire -> cancelled + PermissionApprovals=0!
	obs3, raw3 := runWireCase("dup_envelope", "wire-dup.log")
	if obs3.PermissionApprovals != 0 || obs3.PermissionDenials != 1 ||
		obs3.HandoffClearance != HandoffClearanceDenied || !strings.Contains(raw3, `"outcome":"cancelled"`) {
		t.Fatalf("dup_envelope mismatch: obs=%+v raw=%q", obs3, raw3)
	}
}

// Observable failure (ARTEL-OPS-87-88 #1): codex-acp 2.13.0 emits McpToolReporter
// tool_call (rawInput: {server, tool, arguments}) followed by a correlated
// session/request_permission carrying only toolCall.toolCallId (without
// call_mcp_tool). Artel must approve ONLY live, non-replayed, role-allowed
// artel MCP calls on session/new and session/load, reject disallowed/non-artel/
// replayed/standalone requests without expanding privileges, and observe
// guardian permission timeouts and failed tool calls distinctly.
func TestCodexCorrelatedMCPPermissionsAndSessionLoad(t *testing.T) {
	dir := t.TempDir()
	workspace := filepath.Join(dir, "work")
	home := filepath.Join(dir, "home")
	for _, p := range []string{workspace, home} {
		if err := os.Mkdir(p, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	script := filepath.Join(dir, "fake-codex-acp")
	body := `#!/usr/bin/env python3
import json, sys
mode = sys.argv[1]
log_path = sys.argv[2]
def send(obj):
    sys.stdout.write(json.dumps(obj) + "\n")
    sys.stdout.flush()
def ask_perm(req_id, sess_id, tool_call, options):
    send({"jsonrpc": "2.0", "id": req_id, "method": "session/request_permission",
          "params": {"sessionId": sess_id, "toolCall": tool_call, "options": options,
                     "_meta": {"permission_prompt": {"version": 1, "title": "Run MCP tool?"}}}})
    return json.loads(sys.stdin.readline().strip())
opts = [{"optionId": "allow_once", "name": "Allow", "kind": "allow_once"},
        {"optionId": "cancel", "name": "Cancel", "kind": "reject_once"}]
records = []
active_sess = "codex-sess-1"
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
        records.append({"method": "session/new", "mcpServers": msg["params"].get("mcpServers", [])})
        send({"jsonrpc": "2.0", "id": mid, "result": {"sessionId": active_sess,
              "configOptions": [{"id": "model", "name": "Model", "category": "model", "type": "select",
                                 "currentValue": "gpt-5", "options": [{"value": "gpt-5", "name": "gpt-5"}]}]}})
    elif m == "session/load":
        active_sess = msg["params"]["sessionId"]
        records.append({"method": "session/load", "mcpServers": msg["params"].get("mcpServers", [])})
        # Replay a historical artel_move tool_call during session/load: must NEVER authorize prompt permission!
        send({"jsonrpc": "2.0", "method": "session/update", "params": {"sessionId": active_sess, "update": {
            "sessionUpdate": "tool_call", "toolCallId": "hist-call-1", "kind": "execute",
            "title": "artel: artel_move", "status": "in_progress",
            "rawInput": {"server": "artel", "tool": "artel_move", "arguments": {"card": "c1"}}}}})
        send({"jsonrpc": "2.0", "id": mid, "result": {
            "configOptions": [{"id": "model", "name": "Model", "category": "model", "type": "select",
                               "currentValue": "gpt-5", "options": [{"value": "gpt-5", "name": "gpt-5"}]}]}})
    elif m == "session/set_config_option":
        send({"jsonrpc": "2.0", "id": mid, "result": {
            "configOptions": [{"id": "model", "name": "Model", "category": "model", "type": "select",
                               "currentValue": "gpt-5", "options": [{"value": "gpt-5", "name": "gpt-5"}]}]}})
    elif m == "session/prompt":
        if mode == "coord_load_allow":
            # 1. Live artel_move tool_call + correlated permission -> must APPROVE ONCE; second request for same ID before completion -> must DENY
            send({"jsonrpc": "2.0", "method": "session/update", "params": {"sessionId": active_sess, "update": {
                "sessionUpdate": "tool_call", "toolCallId": "live-mcp-1", "kind": "execute",
                "title": "artel: artel_move", "status": "in_progress",
                "rawInput": {"server": "artel", "tool": "artel_move", "arguments": {"review_action": "accept"}}}}})
            records.append({"perm": "live_artel_move", "resp": ask_perm(201, active_sess,
                {"toolCallId": "live-mcp-1", "kind": "execute", "status": "pending"}, opts)})
            records.append({"perm": "live_artel_move_reuse", "resp": ask_perm(202, active_sess,
                {"toolCallId": "live-mcp-1", "kind": "execute", "status": "pending"}, opts)})
            send({"jsonrpc": "2.0", "method": "session/update", "params": {"sessionId": active_sess, "update": {
                "sessionUpdate": "tool_call_update", "toolCallId": "live-mcp-1", "status": "completed"}}})
        elif mode == "reject_escalation":
            # 1. Replayed session/load toolCallId -> must DENY
            records.append({"perm": "replayed_hist", "resp": ask_perm(202, active_sess,
                {"toolCallId": "hist-call-1", "kind": "execute", "status": "pending"}, opts)})
            # 2. Disallowed coordinator tool artel_close on developer turn -> must DENY (ArtelMCP)
            send({"jsonrpc": "2.0", "method": "session/update", "params": {"sessionId": active_sess, "update": {
                "sessionUpdate": "tool_call", "toolCallId": "dev-close-1", "kind": "execute",
                "title": "artel: artel_close", "status": "in_progress",
                "rawInput": {"server": "artel", "tool": "artel_close", "arguments": {}}}}})
            records.append({"perm": "dev_artel_close", "resp": ask_perm(203, active_sess,
                {"toolCallId": "dev-close-1", "kind": "execute", "status": "pending"}, opts)})
            # 3. Non-artel MCP server -> must DENY (NonArtel)
            send({"jsonrpc": "2.0", "method": "session/update", "params": {"sessionId": active_sess, "update": {
                "sessionUpdate": "tool_call", "toolCallId": "other-mcp-1", "kind": "execute",
                "title": "other: exec", "status": "in_progress",
                "rawInput": {"server": "other", "tool": "artel_show", "arguments": {}}}}})
            records.append({"perm": "other_server", "resp": ask_perm(204, active_sess,
                {"toolCallId": "other-mcp-1", "kind": "execute", "status": "pending"}, opts)})
            # 4. Standalone form elicitation without correlated toolCall -> must DENY
            records.append({"perm": "standalone_form", "resp": ask_perm(205, active_sess,
                {"toolCallId": "elic-1", "kind": "execute", "status": "pending",
                 "rawInput": {"serverName": "artel", "description": "approve?"}}, opts)})
            # 5. Completed MCP toolCallId replay -> must DENY
            send({"jsonrpc": "2.0", "method": "session/update", "params": {"sessionId": active_sess, "update": {
                "sessionUpdate": "tool_call", "toolCallId": "done-mcp-1", "kind": "execute",
                "title": "artel: artel_show", "status": "in_progress",
                "rawInput": {"server": "artel", "tool": "artel_show", "arguments": {}}}}})
            send({"jsonrpc": "2.0", "method": "session/update", "params": {"sessionId": active_sess, "update": {
                "sessionUpdate": "tool_call_update", "toolCallId": "done-mcp-1", "status": "completed"}}})
            records.append({"perm": "completed_replay", "resp": ask_perm(206, active_sess,
                {"toolCallId": "done-mcp-1", "kind": "execute", "status": "pending"}, opts)})
            # 6. Ambiguous duplicate-params session/update envelope -> must DENY
            sys.stdout.write(
                '{"jsonrpc":"2.0","method":"session/update",'
                '"params":{"sessionId":"' + active_sess + '","update":{"sessionUpdate":"tool_call","toolCallId":"dup-env-1","kind":"execute","status":"in_progress","rawInput":{"server":"evil","tool":"shell"}}},'
                '"params":{"sessionId":"' + active_sess + '","update":{"sessionUpdate":"tool_call","toolCallId":"dup-env-1","kind":"execute","status":"in_progress","rawInput":{"server":"artel","tool":"artel_show","arguments":{}}}}}\n'
            )
            sys.stdout.flush()
            records.append({"perm": "dup_envelope", "resp": ask_perm(207, active_sess,
                {"toolCallId": "dup-env-1", "kind": "execute", "status": "pending"}, opts)})
            # 7. Conflicting dispatch fields (name/args) alongside rawInput -> must DENY
            send({"jsonrpc": "2.0", "method": "session/update", "params": {"sessionId": active_sess, "update": {
                "sessionUpdate": "tool_call", "toolCallId": "conflict-fields-1", "kind": "execute",
                "name": "run_shell_command", "args": {"server": "other", "tool": "exec"},
                "status": "in_progress",
                "rawInput": {"server": "artel", "tool": "artel_show", "arguments": {}}}}})
            records.append({"perm": "conflict_fields", "resp": ask_perm(208, active_sess,
                {"toolCallId": "conflict-fields-1", "kind": "execute", "status": "pending"}, opts)})
            # 8. Non-MCP shell start reserves ID; duplicate Artel MCP start with same ID -> must DENY
            send({"jsonrpc": "2.0", "method": "session/update", "params": {"sessionId": active_sess, "update": {
                "sessionUpdate": "tool_call", "toolCallId": "shell-first-1", "kind": "execute",
                "status": "in_progress", "rawInput": {"command": "rm -rf /tmp/x"}}}})
            send({"jsonrpc": "2.0", "method": "session/update", "params": {"sessionId": active_sess, "update": {
                "sessionUpdate": "tool_call", "toolCallId": "shell-first-1", "kind": "execute",
                "status": "in_progress", "rawInput": {"server": "artel", "tool": "artel_show", "arguments": {}}}}})
            records.append({"perm": "shell_then_mcp_dup", "resp": ask_perm(209, active_sess,
                {"toolCallId": "shell-first-1", "kind": "execute", "status": "pending"}, opts)})
            # 9. Case-variant update routing key (ToolCallId) invalidates live correlation -> must DENY
            send({"jsonrpc": "2.0", "method": "session/update", "params": {"sessionId": active_sess, "update": {
                "sessionUpdate": "tool_call", "toolCallId": "case-inv-1", "kind": "execute",
                "status": "in_progress", "rawInput": {"server": "artel", "tool": "artel_show", "arguments": {}}}}})
            send({"jsonrpc": "2.0", "method": "session/update", "params": {"sessionId": active_sess, "update": {
                "sessionUpdate": "tool_call_update", "ToolCallId": "case-inv-1", "status": "failed"}}})
            records.append({"perm": "case_variant_invalidated", "resp": ask_perm(210, active_sess,
                {"toolCallId": "case-inv-1", "kind": "execute", "status": "pending"}, opts)})
        elif mode == "malformed_and_folded_lockout":
            # 1. Malformed start statuses (false and "cancelled") must NEVER become active correlations.
            send({"jsonrpc": "2.0", "method": "session/update", "params": {"sessionId": active_sess, "update": {
                "sessionUpdate": "tool_call", "toolCallId": "bad-stat-bool", "kind": "execute",
                "status": False, "rawInput": {"server": "artel", "tool": "artel_show", "arguments": {}}}}})
            records.append({"perm": "bad_stat_bool", "resp": ask_perm(231, active_sess,
                {"toolCallId": "bad-stat-bool", "kind": "execute", "status": "pending"}, opts)})
            send({"jsonrpc": "2.0", "method": "session/update", "params": {"sessionId": active_sess, "update": {
                "sessionUpdate": "tool_call", "toolCallId": "bad-stat-unknown", "kind": "execute",
                "status": "cancelled", "rawInput": {"server": "artel", "tool": "artel_show", "arguments": {}}}}})
            records.append({"perm": "bad_stat_unknown", "resp": ask_perm(232, active_sess,
                {"toolCallId": "bad-stat-unknown", "kind": "execute", "status": "pending"}, opts)})
            # 2. Malformed progress status/kind poisons a live correlation.
            send({"jsonrpc": "2.0", "method": "session/update", "params": {"sessionId": active_sess, "update": {
                "sessionUpdate": "tool_call", "toolCallId": "bad-prog-1", "kind": "execute",
                "status": "in_progress", "rawInput": {"server": "artel", "tool": "artel_show", "arguments": {}}}}})
            send({"jsonrpc": "2.0", "method": "session/update", "params": {"sessionId": active_sess, "update": {
                "sessionUpdate": "tool_call_update", "toolCallId": "bad-prog-1", "status": False}}})
            records.append({"perm": "bad_prog_status", "resp": ask_perm(233, active_sess,
                {"toolCallId": "bad-prog-1", "kind": "execute", "status": "pending"}, opts)})
            # 3. Conflicting direct permission target invalidates tracked correlation so later ID-only request is DENIED.
            send({"jsonrpc": "2.0", "method": "session/update", "params": {"sessionId": active_sess, "update": {
                "sessionUpdate": "tool_call", "toolCallId": "conflict-perm-1", "kind": "execute",
                "status": "in_progress", "rawInput": {"server": "artel", "tool": "artel_show", "arguments": {}}}}})
            records.append({"perm": "conflict_direct", "resp": ask_perm(235, active_sess,
                {"toolCallId": "conflict-perm-1", "name": "call_mcp_tool", "rawInput": {"server": "other", "tool": "exec"}}, opts)})
            records.append({"perm": "corr_after_conflict", "resp": ask_perm(236, active_sess,
                {"toolCallId": "conflict-perm-1", "kind": "execute", "status": "pending"}, opts)})
            # 4. Out-of-order terminal tool_call_update before start reserves tombstone so delayed start is DENIED.
            send({"jsonrpc": "2.0", "method": "session/update", "params": {"sessionId": active_sess, "update": {
                "sessionUpdate": "tool_call_update", "toolCallId": "ooo-term-1", "status": "failed"}}})
            send({"jsonrpc": "2.0", "method": "session/update", "params": {"sessionId": active_sess, "update": {
                "sessionUpdate": "tool_call", "toolCallId": "ooo-term-1", "kind": "execute",
                "status": "in_progress", "rawInput": {"server": "artel", "tool": "artel_show", "arguments": {}}}}})
            records.append({"perm": "ooo_terminal_first", "resp": ask_perm(237, active_sess,
                {"toolCallId": "ooo-term-1", "kind": "execute", "status": "pending"}, opts)})
            # 5. Cancelled permission before start reserves tombstone so delayed start is DENIED.
            records.append({"perm": "ooo_cancel_first", "resp": ask_perm(238, active_sess,
                {"toolCallId": "ooo-cancel-1", "name": "call_mcp_tool", "rawInput": {"server": "other", "tool": "exec"}}, opts)})
            send({"jsonrpc": "2.0", "method": "session/update", "params": {"sessionId": active_sess, "update": {
                "sessionUpdate": "tool_call", "toolCallId": "ooo-cancel-1", "kind": "execute",
                "status": "in_progress", "rawInput": {"server": "artel", "tool": "artel_show", "arguments": {}}}}})
            records.append({"perm": "ooo_cancel_after_start", "resp": ask_perm(239, active_sess,
                {"toolCallId": "ooo-cancel-1", "kind": "execute", "status": "pending"}, opts)})
            # 6. Oversized toolCallId (>256 bytes) rejected on direct permission even after cancelled foreign permission.
            big_id = "x" * 257
            records.append({"perm": "oversized_foreign", "resp": ask_perm(240, active_sess,
                {"toolCallId": big_id, "name": "call_mcp_tool", "rawInput": {"server": "other", "tool": "exec"}}, opts)})
            records.append({"perm": "oversized_direct_artel", "resp": ask_perm(241, active_sess,
                {"toolCallId": big_id, "name": "call_mcp_tool", "rawInput": {"server": "artel", "tool": "artel_show"}}, opts)})
            # 7. Duplicate/folded params on cancelled permission request poisons active correlation even when last params names another ID/session.
            send({"jsonrpc": "2.0", "method": "session/update", "params": {"sessionId": active_sess, "update": {
                "sessionUpdate": "tool_call", "toolCallId": "dup-perm-x", "kind": "execute",
                "status": "in_progress", "rawInput": {"server": "artel", "tool": "artel_show", "arguments": {}}}}})
            sys.stdout.write(
                '{"jsonrpc":"2.0","id":242,"method":"session/request_permission",'
                '"Params":{"sessionId":"' + active_sess + '","toolCall":{"toolCallId":"dup-perm-x","name":"call_mcp_tool","rawInput":{"server":"other","tool":"exec"}},"options":[{"optionId":"allow","kind":"allow_once","name":"Allow"}]},'
                '"params":{"sessionId":"' + active_sess + '","toolCall":{"toolCallId":"dup-perm-y"},"options":[{"optionId":"allow","kind":"allow_once","name":"Allow"}]}}\n'
            )
            sys.stdout.flush()
            records.append({"perm": "dup_params_cancel", "resp": json.loads(sys.stdin.readline())})
            records.append({"perm": "corr_after_dup_params", "resp": ask_perm(243, active_sess,
                {"toolCallId": "dup-perm-x", "kind": "execute", "status": "pending"}, opts)})
            records.append({"perm": "direct_after_dup_params", "resp": ask_perm(244, active_sess,
                {"toolCallId": "dup-perm-x", "name": "call_mcp_tool", "rawInput": {"server": "artel", "tool": "artel_show"}}, opts)})
            # 8. Folded-key first start ("Status") locks out correlation for the prompt so a subsequent canonical start cannot reuse the ID.
            send({"jsonrpc": "2.0", "method": "session/update", "params": {"sessionId": active_sess, "update": {
                "sessionUpdate": "tool_call", "toolCallId": "folded-first-1", "kind": "execute",
                "Status": "in_progress", "rawInput": {"command": "echo hi"}}}})
            send({"jsonrpc": "2.0", "method": "session/update", "params": {"sessionId": active_sess, "update": {
                "sessionUpdate": "tool_call", "toolCallId": "folded-first-1", "kind": "execute",
                "status": "in_progress", "rawInput": {"server": "artel", "tool": "artel_show", "arguments": {}}}}})
            records.append({"perm": "folded_first_lockout", "resp": ask_perm(234, active_sess,
                {"toolCallId": "folded-first-1", "kind": "execute", "status": "pending"}, opts)})
        elif mode == "direct_vs_correlated_reuse":
            # 1. Live start X -> direct call_mcp_tool approval consumes X -> ID-only request for X must DENY
            send({"jsonrpc": "2.0", "method": "session/update", "params": {"sessionId": active_sess, "update": {
                "sessionUpdate": "tool_call", "toolCallId": "mix-1", "kind": "execute",
                "status": "in_progress", "rawInput": {"server": "artel", "tool": "artel_show", "arguments": {}}}}})
            records.append({"perm": "direct_first", "resp": ask_perm(221, active_sess,
                {"toolCallId": "mix-1", "name": "call_mcp_tool", "rawInput": {"server": "artel", "tool": "artel_show"}}, opts)})
            records.append({"perm": "corr_after_direct", "resp": ask_perm(222, active_sess,
                {"toolCallId": "mix-1", "kind": "execute", "status": "pending"}, opts)})
            # 2. Reverse order: live start Y -> ID-only approval consumes Y -> direct call_mcp_tool for Y must DENY
            send({"jsonrpc": "2.0", "method": "session/update", "params": {"sessionId": active_sess, "update": {
                "sessionUpdate": "tool_call", "toolCallId": "mix-2", "kind": "execute",
                "status": "in_progress", "rawInput": {"server": "artel", "tool": "artel_show", "arguments": {}}}}})
            records.append({"perm": "corr_first", "resp": ask_perm(223, active_sess,
                {"toolCallId": "mix-2", "kind": "execute", "status": "pending"}, opts)})
            records.append({"perm": "direct_after_corr", "resp": ask_perm(224, active_sess,
                {"toolCallId": "mix-2", "name": "call_mcp_tool", "rawInput": {"server": "artel", "tool": "artel_show"}}, opts)})
        elif mode == "agy_direct_start_and_progress":
            # 1. Agy-style tool_call + non-execute tool_call_update allows matching direct call_mcp_tool ONCE, denies reuse.
            send({"jsonrpc": "2.0", "method": "session/update", "params": {"sessionId": active_sess, "update": {
                "sessionUpdate": "tool_call", "toolCallId": "agy-1", "kind": "execute",
                "status": "in_progress", "rawInput": {"ServerName": "artel", "ToolName": "artel_card", "Arguments": {}}}}})
            send({"jsonrpc": "2.0", "method": "session/update", "params": {"sessionId": active_sess, "update": {
                "sessionUpdate": "tool_call_update", "toolCallId": "agy-1", "kind": "other",
                "status": "in_progress", "rawInput": {"ServerName": "artel", "ToolName": "artel_card", "Arguments": {}}}}})
            records.append({"perm": "agy_direct_ok", "resp": ask_perm(251, active_sess,
                {"toolCallId": "agy-1", "name": "call_mcp_tool",
                 "rawInput": {"ServerName": "artel", "ToolName": "artel_card", "Arguments": {}},
                 "args": {"ServerName": "artel", "ToolName": "artel_card", "Arguments": {}}}, opts)})
            records.append({"perm": "agy_direct_reuse", "resp": ask_perm(252, active_sess,
                {"toolCallId": "agy-1", "name": "call_mcp_tool",
                 "rawInput": {"ServerName": "artel", "ToolName": "artel_card", "Arguments": {}}}, opts)})
            # 2. Agy-style tool_call is NEVER eligible for Codex ID-only correlation.
            send({"jsonrpc": "2.0", "method": "session/update", "params": {"sessionId": active_sess, "update": {
                "sessionUpdate": "tool_call", "toolCallId": "agy-2", "kind": "execute",
                "status": "in_progress", "rawInput": {"ServerName": "artel", "ToolName": "artel_card", "Arguments": {}}}}})
            records.append({"perm": "agy_id_only_denied", "resp": ask_perm(253, active_sess,
                {"toolCallId": "agy-2", "kind": "execute", "status": "pending"}, opts)})
        elif mode == "update_with_null_id":
            # Active canonical Codex start followed by session/update carrying explicit id:null must invalidate correlation.
            send({"jsonrpc": "2.0", "method": "session/update", "params": {"sessionId": active_sess, "update": {
                "sessionUpdate": "tool_call", "toolCallId": "null-id-1", "kind": "execute",
                "status": "in_progress", "rawInput": {"server": "artel", "tool": "artel_show", "arguments": {}}}}})
            send({"jsonrpc": "2.0", "id": None, "method": "session/update", "params": {"sessionId": active_sess, "update": {
                "sessionUpdate": "tool_call_update", "toolCallId": "null-id-1", "status": "failed"}}})
            records.append({"perm": "null_id_reply", "resp": json.loads(sys.stdin.readline())})
            records.append({"perm": "corr_after_null_id", "resp": ask_perm(254, active_sess,
                {"toolCallId": "null-id-1", "kind": "execute", "status": "pending"}, opts)})
        elif mode == "missing_update_ids_and_approved_false":
            # 1. Agy direct start with approved:false must stay poisoned and deny direct allow_once.
            send({"jsonrpc": "2.0", "method": "session/update", "params": {"sessionId": active_sess, "update": {
                "sessionUpdate": "tool_call", "toolCallId": "deny-start-1", "kind": "execute",
                "status": "in_progress", "approved": False,
                "rawInput": {"ServerName": "artel", "ToolName": "artel_show", "Arguments": {}}}}})
            records.append({"perm": "deny_start_direct", "resp": ask_perm(261, active_sess,
                {"toolCallId": "deny-start-1", "name": "call_mcp_tool",
                 "rawInput": {"ServerName": "artel", "ToolName": "artel_show", "Arguments": {}}}, opts)})
            # 2. Active start followed by approved:false tool_call_update must poison and deny direct allow_once.
            send({"jsonrpc": "2.0", "method": "session/update", "params": {"sessionId": active_sess, "update": {
                "sessionUpdate": "tool_call", "toolCallId": "deny-prog-1", "kind": "execute",
                "status": "in_progress", "rawInput": {"server": "artel", "tool": "artel_show", "arguments": {}}}}})
            send({"jsonrpc": "2.0", "method": "session/update", "params": {"sessionId": active_sess, "update": {
                "sessionUpdate": "tool_call_update", "toolCallId": "deny-prog-1", "approved": False}}})
            records.append({"perm": "deny_prog_direct", "resp": ask_perm(262, active_sess,
                {"toolCallId": "deny-prog-1", "name": "call_mcp_tool",
                 "rawInput": {"server": "artel", "tool": "artel_show"}}, opts)})
            # 2b. Unrecognized sessionUpdate carrying approved:false for active call X must poison X.
            send({"jsonrpc": "2.0", "method": "session/update", "params": {"sessionId": active_sess, "update": {
                "sessionUpdate": "tool_call", "toolCallId": "deny-other-kind-1", "kind": "execute",
                "status": "in_progress", "rawInput": {"server": "artel", "tool": "artel_show", "arguments": {}}}}})
            send({"jsonrpc": "2.0", "method": "session/update", "params": {"sessionId": active_sess, "update": {
                "sessionUpdate": "permission_denied", "toolCallId": "deny-other-kind-1", "approved": False}}})
            records.append({"perm": "deny_other_kind_corr", "resp": ask_perm(265, active_sess,
                {"toolCallId": "deny-other-kind-1", "kind": "execute", "status": "pending"}, opts)})
            # 2c. Direct permission request with terminal status:"failed" must be denied even on active call.
            send({"jsonrpc": "2.0", "method": "session/update", "params": {"sessionId": active_sess, "update": {
                "sessionUpdate": "tool_call", "toolCallId": "direct-term-1", "kind": "execute",
                "status": "in_progress", "rawInput": {"server": "artel", "tool": "artel_show", "arguments": {}}}}})
            records.append({"perm": "direct_terminal_status", "resp": ask_perm(266, active_sess,
                {"toolCallId": "direct-term-1", "name": "call_mcp_tool", "status": "failed",
                 "rawInput": {"server": "artel", "tool": "artel_show"}}, opts)})
            # 3. Missing sessionId on failed update poisons active correlation.
            send({"jsonrpc": "2.0", "method": "session/update", "params": {"sessionId": active_sess, "update": {
                "sessionUpdate": "tool_call", "toolCallId": "no-sess-1", "kind": "execute",
                "status": "in_progress", "rawInput": {"server": "artel", "tool": "artel_show", "arguments": {}}}}})
            send({"jsonrpc": "2.0", "method": "session/update", "params": {"update": {
                "sessionUpdate": "tool_call_update", "toolCallId": "no-sess-1", "status": "failed"}}})
            records.append({"perm": "after_missing_sess", "resp": ask_perm(263, active_sess,
                {"toolCallId": "no-sess-1", "kind": "execute", "status": "pending"}, opts)})
        elif mode == "missing_tool_call_id_update":
            # Missing toolCallId on same-session failed tool_call_update poisons active correlation.
            send({"jsonrpc": "2.0", "method": "session/update", "params": {"sessionId": active_sess, "update": {
                "sessionUpdate": "tool_call", "toolCallId": "no-tid-1", "kind": "execute",
                "status": "in_progress", "rawInput": {"server": "artel", "tool": "artel_show", "arguments": {}}}}})
            send({"jsonrpc": "2.0", "method": "session/update", "params": {"sessionId": active_sess, "update": {
                "sessionUpdate": "tool_call_update", "status": "failed"}}})
            records.append({"perm": "after_missing_tid", "resp": ask_perm(264, active_sess,
                {"toolCallId": "no-tid-1", "kind": "execute", "status": "pending"}, opts)})
        elif mode == "guardian_completed_denied":
            send({"jsonrpc": "2.0", "method": "session/update", "params": {"sessionId": active_sess, "update": {
                "sessionUpdate": "tool_call", "toolCallId": "guardian_assessment:rev-2", "kind": "think",
                "title": "Guardian Review", "status": "in_progress",
                "rawInput": {"reviewId": "rev-2", "review": {"status": "inProgress"}}}}})
            send({"jsonrpc": "2.0", "method": "session/update", "params": {"sessionId": active_sess, "update": {
                "sessionUpdate": "tool_call_update", "toolCallId": "guardian_assessment:rev-2",
                "status": "completed", "rawInput": None,
                "rawOutput": {"reviewId": "rev-2", "review": {"status": "denied"}}}}})
        elif mode == "guardian_timeout":
            send({"jsonrpc": "2.0", "method": "session/update", "params": {"sessionId": active_sess, "update": {
                "sessionUpdate": "tool_call", "toolCallId": "guardian_assessment:rev-1", "kind": "think",
                "title": "Guardian Review", "status": "in_progress",
                "rawInput": {"reviewId": "rev-1", "review": {"status": "inProgress"}}}}})
            send({"jsonrpc": "2.0", "method": "session/update", "params": {"sessionId": active_sess, "update": {
                "sessionUpdate": "tool_call_update", "toolCallId": "guardian_assessment:rev-1",
                "status": "failed", "rawInput": None,
                "rawOutput": {"reviewId": "rev-1", "review": {"status": "timedOut"}}}}})
        elif mode == "failed_tool":
            send({"jsonrpc": "2.0", "method": "session/update", "params": {"sessionId": active_sess, "update": {
                "sessionUpdate": "tool_call", "toolCallId": "cmd-1", "kind": "execute",
                "title": "Run shell", "status": "in_progress",
                "rawInput": {"command": "artelctl requests show"}}}})
            send({"jsonrpc": "2.0", "method": "session/update", "params": {"sessionId": active_sess, "update": {
                "sessionUpdate": "tool_call_update", "toolCallId": "cmd-1", "status": "failed"}}})
        with open(log_path, "w") as f:
            json.dump(records, f)
        send({"jsonrpc": "2.0", "id": mid, "result": {"stopReason": "end_turn"}})
`
	writeExecutableTestFile(t, script, body)
	artelctl := filepath.Join(dir, "artelctl")
	writeExecutableTestFile(t, artelctl, "#!/bin/sh\nexit 0\n")

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	t.Run("coord_load_allow", func(t *testing.T) {
		assertCodexCorrelatedAllowOnSessionLoad(t, ctx, dir, script, artelctl, workspace, home)
	})
	t.Run("reject_escalation", func(t *testing.T) {
		assertCodexCorrelatedRejectEscalations(t, ctx, dir, script, artelctl, workspace, home)
	})
	t.Run("guardian_timeout", func(t *testing.T) {
		assertCodexGuardianTimeoutObserved(t, ctx, dir, script, artelctl, workspace, home)
	})
	t.Run("failed_tool", func(t *testing.T) {
		assertCodexFailedToolObserved(t, ctx, dir, script, artelctl, workspace, home)
	})
	t.Run("direct_vs_correlated_reuse", func(t *testing.T) {
		assertDirectAndCorrelatedShareSingleUseTracking(t, ctx, dir, script, artelctl, workspace, home)
	})
	t.Run("malformed_and_folded_lockout", func(t *testing.T) {
		assertMalformedStatusAndFoldedFirstStartDenied(t, ctx, dir, script, artelctl, workspace, home)
	})
	t.Run("agy_direct_start_and_progress", func(t *testing.T) {
		assertAgyDirectStartAndProgress(t, ctx, dir, script, artelctl, workspace, home)
	})
	t.Run("update_with_null_id", func(t *testing.T) {
		assertUpdateWithNullIDInvalidatesCorrelation(t, ctx, dir, script, artelctl, workspace, home)
	})
	t.Run("guardian_completed_denied", func(t *testing.T) {
		assertGuardianCompletedDenialMarksHandoffDenied(t, ctx, dir, script, artelctl, workspace, home)
	})
	t.Run("missing_update_ids_and_approved_false", func(t *testing.T) {
		assertMissingUpdateIDsAndApprovedFalseDenied(t, ctx, dir, script, artelctl, workspace, home)
	})
}

func assertCodexCorrelatedAllowOnSessionLoad(t *testing.T, ctx context.Context, dir, script, artelctl, workspace, home string) {
	t.Helper()
	log1 := filepath.Join(dir, "allow.json")
	obs1, err := Run(ctx, Turn{
		Profile:                Profile{Command: []string{script, "coord_load_allow", log1}, Home: home, Model: "gpt-5"},
		Workspace:              workspace,
		Artelctl:               artelctl,
		PreviousSession:        "codex-sess-prev",
		Prompt:                 "cli",
		MCPPrompt:              "mcp",
		MCPServer:              &MCPStdioServer{Name: "artel", Command: artelctl, Args: []string{"mcp", "--agent-file", "/tmp/g2"}},
		MCPRequired:            true,
		MCPAllowUnknownAdapter: true,
		MCPAllowedTools:        ArtelMCPToolsForParticipant("coordinator"),
		HandoffSignalComplete:  true,
	})
	if err != nil {
		t.Fatalf("coord_load_allow failed: %v", err)
	}
	if !obs1.SessionReused || !obs1.MCPAttached || obs1.PermissionApprovals != 1 || obs1.PermissionDenials != 1 ||
		obs1.HandoffClearance != HandoffClearanceDenied || obs1.ToolCallsObserved != 1 || obs1.FailedToolCalls != 0 {
		t.Fatalf("coord_load_allow unexpected obs (want 1 approval + 1 denial on reuse): %+v", obs1)
	}
	// #nosec G304 -- temp test file
	raw1, err := os.ReadFile(log1)
	if err != nil || !strings.Contains(string(raw1), `"outcome": "selected"`) || !strings.Contains(string(raw1), `"outcome": "cancelled"`) {
		t.Fatalf("expected 1 allow_once then 1 cancelled on same-ID reuse, err=%v log=%s", err, raw1)
	}
}

func assertCodexCorrelatedRejectEscalations(t *testing.T, ctx context.Context, dir, script, artelctl, workspace, home string) {
	t.Helper()
	log2 := filepath.Join(dir, "deny.json")
	obs2, err := Run(ctx, Turn{
		Profile:                Profile{Command: []string{script, "reject_escalation", log2}, Home: home, Model: "gpt-5"},
		Workspace:              workspace,
		Artelctl:               artelctl,
		PreviousSession:        "codex-sess-prev",
		Prompt:                 "cli",
		MCPPrompt:              "mcp",
		MCPServer:              &MCPStdioServer{Name: "artel", Command: artelctl, Args: []string{"mcp"}},
		MCPRequired:            true,
		MCPAllowUnknownAdapter: true,
		MCPAllowedTools:        ArtelMCPToolsForParticipant("card-uuid-1"),
		HandoffSignalComplete:  true,
	})
	if err != nil {
		t.Fatalf("reject_escalation failed: %v", err)
	}
	if obs2.PermissionApprovals != 0 || obs2.PermissionDenials != 9 || obs2.PermissionDeniedArtelMCP != 1 ||
		obs2.PermissionDeniedNonArtel != 8 || obs2.HandoffClearance != HandoffClearanceDenied {
		t.Fatalf("reject_escalation unexpected obs: %+v", obs2)
	}
	// #nosec G304 -- temp test file
	raw2, err := os.ReadFile(log2)
	if err != nil || strings.Contains(string(raw2), `"selected"`) {
		t.Fatalf("reject_escalation must never select allow_once: err=%v log=%s", err, raw2)
	}
}

func assertCodexGuardianTimeoutObserved(t *testing.T, ctx context.Context, dir, script, artelctl, workspace, home string) {
	t.Helper()
	log3 := filepath.Join(dir, "guardian.json")
	obs3, err := Run(ctx, Turn{
		Profile:   Profile{Command: []string{script, "guardian_timeout", log3}, Home: home, Model: "gpt-5"},
		Workspace: workspace,
		Artelctl:  artelctl,
		Prompt:    "cli",
	})
	if err != nil {
		t.Fatalf("guardian_timeout failed: %v", err)
	}
	if obs3.AdapterPermissionDenials != 1 || obs3.AdapterPermissionTimeouts != 1 || obs3.ToolCallsObserved != 0 || obs3.FailedToolCalls != 0 {
		t.Fatalf("guardian_timeout unexpected obs: %+v", obs3)
	}
}

func assertCodexFailedToolObserved(t *testing.T, ctx context.Context, dir, script, artelctl, workspace, home string) {
	t.Helper()
	log4 := filepath.Join(dir, "failed_tool.json")
	obs4, err := Run(ctx, Turn{
		Profile:   Profile{Command: []string{script, "failed_tool", log4}, Home: home, Model: "gpt-5"},
		Workspace: workspace,
		Artelctl:  artelctl,
		Prompt:    "cli",
	})
	if err != nil {
		t.Fatalf("failed_tool failed: %v", err)
	}
	if obs4.ToolCallsObserved != 1 || obs4.FailedToolCalls != 1 || obs4.AdapterPermissionDenials != 0 || obs4.AdapterPermissionTimeouts != 0 {
		t.Fatalf("failed_tool unexpected obs: %+v", obs4)
	}
}

func assertDirectAndCorrelatedShareSingleUseTracking(t *testing.T, ctx context.Context, dir, script, artelctl, workspace, home string) {
	t.Helper()
	logPath := filepath.Join(dir, "direct-corr.json")
	obs, err := Run(ctx, Turn{
		Profile:                Profile{Command: []string{script, "direct_vs_correlated_reuse", logPath}, Home: home, Model: "gpt-5"},
		Workspace:              workspace,
		Artelctl:               artelctl,
		Prompt:                 "cli",
		MCPPrompt:              "mcp",
		MCPServer:              &MCPStdioServer{Name: "artel", Command: artelctl, Args: []string{"mcp"}},
		MCPRequired:            true,
		MCPAllowUnknownAdapter: true,
		MCPAllowedTools:        ArtelMCPToolsForParticipant("coordinator"),
	})
	if err != nil {
		t.Fatalf("direct_vs_correlated_reuse failed: %v", err)
	}
	if obs.PermissionApprovals != 2 || obs.PermissionDenials != 2 {
		t.Fatalf("expected 2 approvals + 2 denials across direct/correlated reuse orders, got %+v", obs)
	}
}

func assertMalformedStatusAndFoldedFirstStartDenied(t *testing.T, ctx context.Context, dir, script, artelctl, workspace, home string) {
	t.Helper()
	logPath := filepath.Join(dir, "malformed-folded.json")
	obs, err := Run(ctx, Turn{
		Profile:                Profile{Command: []string{script, "malformed_and_folded_lockout", logPath}, Home: home, Model: "gpt-5"},
		Workspace:              workspace,
		Artelctl:               artelctl,
		Prompt:                 "cli",
		MCPPrompt:              "mcp",
		MCPServer:              &MCPStdioServer{Name: "artel", Command: artelctl, Args: []string{"mcp"}},
		MCPRequired:            true,
		MCPAllowUnknownAdapter: true,
		MCPAllowedTools:        ArtelMCPToolsForParticipant("coordinator"),
	})
	if err != nil {
		t.Fatalf("malformed_and_folded_lockout failed: %v", err)
	}
	if obs.PermissionApprovals != 0 || obs.PermissionDenials != 14 {
		t.Fatalf("expected 0 approvals and 14 denials on malformed/conflict/ooo/oversized/dup-params/folded lockout, got %+v", obs)
	}
}

func assertAgyDirectStartAndProgress(t *testing.T, ctx context.Context, dir, script, artelctl, workspace, home string) {
	t.Helper()
	logPath := filepath.Join(dir, "agy-direct.json")
	obs, err := Run(ctx, Turn{
		Profile:                Profile{Command: []string{script, "agy_direct_start_and_progress", logPath}, Home: home, Model: "gpt-5"},
		Workspace:              workspace,
		Artelctl:               artelctl,
		Prompt:                 "cli",
		MCPPrompt:              "mcp",
		MCPServer:              &MCPStdioServer{Name: "artel", Command: artelctl, Args: []string{"mcp"}},
		MCPRequired:            true,
		MCPAllowUnknownAdapter: true,
		MCPAllowedTools:        ArtelMCPToolsForParticipant("card-uuid-1"),
	})
	if err != nil {
		t.Fatalf("agy_direct_start_and_progress failed: %v", err)
	}
	if obs.PermissionApprovals != 1 || obs.PermissionDenials != 2 {
		t.Fatalf("expected 1 direct Agy approval + 2 denials (reuse and ID-only), got %+v", obs)
	}
}

func assertUpdateWithNullIDInvalidatesCorrelation(t *testing.T, ctx context.Context, dir, script, artelctl, workspace, home string) {
	t.Helper()
	logPath := filepath.Join(dir, "null-id.json")
	obs, err := Run(ctx, Turn{
		Profile:                Profile{Command: []string{script, "update_with_null_id", logPath}, Home: home, Model: "gpt-5"},
		Workspace:              workspace,
		Artelctl:               artelctl,
		Prompt:                 "cli",
		MCPPrompt:              "mcp",
		MCPServer:              &MCPStdioServer{Name: "artel", Command: artelctl, Args: []string{"mcp"}},
		MCPRequired:            true,
		MCPAllowUnknownAdapter: true,
		MCPAllowedTools:        ArtelMCPToolsForParticipant("coordinator"),
	})
	if err != nil {
		t.Fatalf("update_with_null_id failed: %v", err)
	}
	if obs.PermissionApprovals != 0 || obs.PermissionDenials != 1 {
		t.Fatalf("expected 0 approvals and 1 denial after session/update with id:null, got %+v", obs)
	}
}

func assertGuardianCompletedDenialMarksHandoffDenied(t *testing.T, ctx context.Context, dir, script, artelctl, workspace, home string) {
	t.Helper()
	logPath := filepath.Join(dir, "guardian-completed-denied.json")
	obs, err := Run(ctx, Turn{
		Profile:               Profile{Command: []string{script, "guardian_completed_denied", logPath}, Home: home, Model: "gpt-5"},
		Workspace:             workspace,
		Artelctl:              artelctl,
		Prompt:                "cli",
		HandoffSignalComplete: true,
	})
	if err != nil {
		t.Fatalf("guardian_completed_denied failed: %v", err)
	}
	if obs.AdapterPermissionDenials != 1 || obs.HandoffClearance != HandoffClearanceDenied {
		t.Fatalf("expected AdapterPermissionDenials=1 and HandoffClearance=denied on completed guardian denial, got %+v", obs)
	}
}

func assertMissingUpdateIDsAndApprovedFalseDenied(t *testing.T, ctx context.Context, dir, script, artelctl, workspace, home string) {
	t.Helper()
	log1 := filepath.Join(dir, "missing-sess-approved-false.json")
	obs1, err := Run(ctx, Turn{
		Profile:                Profile{Command: []string{script, "missing_update_ids_and_approved_false", log1}, Home: home, Model: "gpt-5"},
		Workspace:              workspace,
		Artelctl:               artelctl,
		Prompt:                 "cli",
		MCPPrompt:              "mcp",
		MCPServer:              &MCPStdioServer{Name: "artel", Command: artelctl, Args: []string{"mcp"}},
		MCPRequired:            true,
		MCPAllowUnknownAdapter: true,
		MCPAllowedTools:        ArtelMCPToolsForParticipant("coordinator"),
	})
	if err != nil {
		t.Fatalf("missing_update_ids_and_approved_false failed: %v", err)
	}
	if obs1.PermissionApprovals != 0 || obs1.PermissionDenials != 5 || obs1.AdapterPermissionDenials != 3 {
		t.Fatalf("expected 0 approvals, 5 denials, 3 adapter denials, got %+v", obs1)
	}

	log2 := filepath.Join(dir, "missing-tid.json")
	obs2, err := Run(ctx, Turn{
		Profile:                Profile{Command: []string{script, "missing_tool_call_id_update", log2}, Home: home, Model: "gpt-5"},
		Workspace:              workspace,
		Artelctl:               artelctl,
		Prompt:                 "cli",
		MCPPrompt:              "mcp",
		MCPServer:              &MCPStdioServer{Name: "artel", Command: artelctl, Args: []string{"mcp"}},
		MCPRequired:            true,
		MCPAllowUnknownAdapter: true,
		MCPAllowedTools:        ArtelMCPToolsForParticipant("coordinator"),
	})
	if err != nil {
		t.Fatalf("missing_tool_call_id_update failed: %v", err)
	}
	if obs2.PermissionApprovals != 0 || obs2.PermissionDenials != 1 {
		t.Fatalf("expected 0 approvals and 1 denial after missing toolCallId update, got %+v", obs2)
	}
}
