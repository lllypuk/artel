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
ask_perm = len(sys.argv) > 2 and sys.argv[2] == "ask-perm"
for line in sys.stdin:
    msg = json.loads(line)
    mid = msg.get("id")
    m = msg.get("method")
    with cap.open("a") as f:
        f.write(json.dumps({"method": m, "params": msg.get("params")}) + "\n")
    if m == "initialize":
        res = {"protocolVersion": 1, "agentCapabilities": {"loadSession": True}, "agentInfo": {"name": "mock-agy", "version": "1.0"}}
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
		Profile:   Profile{Command: []string{script, captureFile}, Home: home, Model: "m1"},
		Workspace: workspace, Artelctl: artelctl,
		Prompt: "SHELL_PROMPT_MUST_NOT_BE_USED", MCPPrompt: "MCP_PROMPT_TURN_1",
		MCPServer: &MCPStdioServer{Name: "artel", Command: artelctl, Args: []string{"mcp", "--endpoint", "https://127.0.0.1:7331", "--agent-file", "/tmp/claim1.grant"}},
	})
	if err != nil || !obs1.MCPAttached || obs1.PermissionDenials != 0 {
		t.Fatalf("turn 1 unexpected: obs=%+v err=%v", obs1, err)
	}
	obs2, err := Run(ctx, Turn{
		Profile:   Profile{Command: []string{script, captureFile, "ask-perm"}, Home: home, Model: "m1"},
		Workspace: workspace, Artelctl: artelctl, PreviousSession: "sess-1",
		Prompt: "SHELL_PROMPT_MUST_NOT_BE_USED", MCPPrompt: "MCP_PROMPT_TURN_2",
		MCPServer: &MCPStdioServer{Name: "artel", Command: artelctl, Args: []string{"mcp", "--endpoint", "https://127.0.0.1:7331", "--agent-file", "/tmp/claim2.grant"}},
	})
	if err != nil || !obs2.MCPAttached || !obs2.SessionReused || obs2.PermissionDenials != 1 || obs2.HandoffClearance != HandoffClearanceDenied {
		t.Fatalf("turn 2 unexpected: obs=%+v err=%v", obs2, err)
	}
	assertCapturedMCPFrames(t, captureFile)
	assertSandboxProfileClassifiers(t)
}

func assertCapturedMCPFrames(t *testing.T, captureFile string) {
	t.Helper()
	// #nosec G304 -- reading temporary test capture file
	raw, err := os.ReadFile(captureFile)
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	for _, want := range []string{"/tmp/claim1.grant", "/tmp/claim2.grant", "MCP_PROMPT_TURN_1", "MCP_PROMPT_TURN_2"} {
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
	var foundNew bool
	for _, line := range strings.Split(strings.TrimSpace(text), "\n") {
		var entry struct {
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		if json.Unmarshal([]byte(line), &entry) == nil && entry.Method == "session/new" {
			servers, _ := entry.Params["mcpServers"].([]any)
			if len(servers) != 1 {
				t.Fatalf("expected 1 mcpServer in session/new, got %+v", entry.Params)
			}
			foundNew = true
		}
	}
	if !foundNew {
		t.Fatal("missing captured session/new frame")
	}
}

func assertSandboxProfileClassifiers(t *testing.T) {
	t.Helper()
	if !ProfileUsesSandbox(SandboxedAgyCommand("/usr/bin/agy")) || ProfileUsesSandbox([]string{"/usr/bin/codex-acp"}) {
		t.Fatal("ProfileUsesSandbox classification mismatch")
	}
	if !SupportsArtelStdioMCP(SandboxedAgyCommand("/usr/bin/agy")) ||
		SupportsArtelStdioMCP([]string{"/usr/bin/codex-acp", "--sandbox"}) ||
		SupportsArtelStdioMCP([]string{"/usr/bin/agy", "acp"}) {
		t.Fatal("SupportsArtelStdioMCP must only match sandboxed agy acp profiles")
	}
}
