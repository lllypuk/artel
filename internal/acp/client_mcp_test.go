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
