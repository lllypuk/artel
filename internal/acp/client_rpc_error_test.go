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

func TestClassifyRPCErrorCategoryAndWireNoLeakage(t *testing.T) {
	t.Run("category_classification", func(t *testing.T) {
		cases := []struct {
			name string
			msg  string
			data json.RawMessage
			want string
		}{
			{
				name: "html_doctype_in_message",
				msg:  "<!DOCTYPE html><html><head><title>Error</title></head><body>Unable to load site</body></html>",
				want: RPCErrorCategoryUnexpectedHTMLResponse,
			},
			{
				name: "html_escaped_in_json_data",
				msg:  "upstream error",
				data: json.RawMessage(`{"body":"\u003c!DOCTYPE html\u003e\u003chtml\u003e\u003cbody\u003eUnable to load site\u003c/body\u003e\u003c/html\u003e"}`),
				want: RPCErrorCategoryUnexpectedHTMLResponse,
			},
			{
				name: "non_html_rpc_error_maps_to_unknown",
				msg:  "Authentication required for openai-codex/gpt-6.3-astra",
				data: json.RawMessage(`{"detail":"token expired"}`),
				want: RPCErrorCategoryUnknown,
			},
			{
				name: "plain_prose_mentioning_title_maps_to_unknown",
				msg:  "missing <title> field in request summary",
				want: RPCErrorCategoryUnknown,
			},
			{
				name: "empty_error_maps_to_unknown",
				want: RPCErrorCategoryUnknown,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				if got := classifyRPCErrorCategory(tc.msg, tc.data); got != tc.want {
					t.Fatalf("classifyRPCErrorCategory = %q, want %q", got, tc.want)
				}
			})
		}
	})

	dir := t.TempDir()
	workspace := filepath.Join(dir, "ws")
	home := filepath.Join(dir, "home")
	artelctl := filepath.Join(dir, "artelctl")
	script := filepath.Join(dir, "fake-pi-acp.py")
	writeExecutableTestFile(t, artelctl, "#!/bin/sh\nexit 0\n")
	if err := mkdirPrivate(workspace); err != nil {
		t.Fatal(err)
	}
	if err := mkdirPrivate(home); err != nil {
		t.Fatal(err)
	}
	writeExecutableTestFile(t, script, `#!/usr/bin/env python3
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
        if mode == "setup_html":
            send({"jsonrpc":"2.0","id":mid,"error":{"code":-32000,"message":"<!DOCTYPE html><html><body>Unable to load site CANARY_HTML_SECRET https://api.example/x?token=CANARY_QUERY</body></html>"}})
            continue
        send({"jsonrpc":"2.0","id":mid,"result":{"sessionId":"pi-sess-1","configOptions":[{"id":"model","name":"Model","category":"model","type":"select","currentValue":"openai-codex/gpt-6.3-astra","options":[{"value":"openai-codex/gpt-6.3-astra","name":"astra"}]}]}})
    elif m == "session/set_config_option":
        send({"jsonrpc":"2.0","id":mid,"result":{"configOptions":[{"id":"model","name":"Model","category":"model","type":"select","currentValue":"openai-codex/gpt-6.3-astra","options":[{"value":"openai-codex/gpt-6.3-astra","name":"astra"}]}]}})
    elif m == "session/prompt":
        if mode == "prompt_html":
            send({"jsonrpc":"2.0","id":mid,"error":{"code":-32000,"message":"<!DOCTYPE html><html><body>Unable to load site CANARY_HTML_SECRET Bearer CANARY_TOKEN https://api.example/x?token=CANARY_QUERY</body></html>","data":{"header":"Cookie: CANARY_COOKIE"}}})
        else:
            send({"jsonrpc":"2.0","id":mid,"error":{"code":-32000,"message":"internal upstream failure CANARY_PLAIN_SECRET","data":{"env":"CANARY_ENV"}}})
`)

	canaries := []string{"CANARY_HTML_SECRET", "CANARY_TOKEN", "CANARY_QUERY", "CANARY_COOKIE", "CANARY_PLAIN_SECRET", "CANARY_ENV", "CANARY_PROMPT_BODY", "Unable to load site", "<html"}
	wireCases := []struct {
		mode      string
		wantKind  string
		wantStage string
		wantCat   string
	}{
		{"prompt_html", FailureRPCError, "session_prompt", RPCErrorCategoryUnexpectedHTMLResponse},
		{"prompt_plain", FailureRPCError, "session_prompt", RPCErrorCategoryUnknown},
		{"setup_html", FailureSession, "session_new", RPCErrorCategoryUnexpectedHTMLResponse},
	}
	for _, wc := range wireCases {
		t.Run(wc.mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			obs, err := Run(ctx, Turn{
				Profile:   Profile{Command: []string{script, wc.mode}, Home: home, Model: "openai-codex/gpt-6.3-astra"},
				Workspace: workspace,
				Artelctl:  artelctl,
				Prompt:    "CANARY_PROMPT_BODY",
			})
			if err == nil {
				t.Fatalf("expected RPC error for mode %s", wc.mode)
			}
			if obs.FailureKind != wc.wantKind || obs.FailureStage != wc.wantStage ||
				obs.RPCCode == nil || *obs.RPCCode != -32000 || obs.RPCErrorCategory != wc.wantCat {
				t.Fatalf("mode %s unexpected obs: %+v", wc.mode, obs)
			}
			if obs.Adapter == nil || *obs.Adapter != AdapterPi || obs.AdapterVersion == nil || *obs.AdapterVersion != "0.1.9" {
				t.Fatalf("mode %s unexpected adapter info: %+v", wc.mode, obs.SessionInfo)
			}
			errText := err.Error()
			for _, secret := range canaries {
				if strings.Contains(errText, secret) {
					t.Fatalf("mode %s leaked %q in error %q", wc.mode, secret, errText)
				}
			}
		})
	}
}

func mkdirPrivate(path string) error {
	return os.MkdirAll(path, 0o700)
}
