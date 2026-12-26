package acp

import (
	"context"
	"encoding/json"
	"os"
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
