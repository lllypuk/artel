package acp

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"
)

const missingModelFixtureAgent = `import json, os, subprocess, sys, time
from pathlib import Path

case_name = sys.argv[1]
session_id = ""
model = "gpt-6.2-astra"
model_val = "other"

def send(obj):
    print(json.dumps({"jsonrpc": "2.0", **obj}), flush=True)

mode_opt = {
    "id": "mode",
    "type": "select",
    "category": "mode",
    "currentValue": "auto",
    "options": [{"value": "auto", "name": "Auto"}, {"value": "manual", "name": "Manual"}],
}

def raw_session_response(req_id):
    raw_cases = {
        "raw-case-colliding-id-model-mode": '{"jsonrpc":"2.0","id":__ID__,"result":{"configOptions":[{"id":"model","ID":"mode","type":"boolean","currentValue":true}]}}',
        "raw-new-case-colliding-id-model-mode": '{"jsonrpc":"2.0","id":__ID__,"result":{"sessionId":"sess-new","configOptions":[{"id":"model","ID":"mode","type":"boolean","currentValue":true}]}}',
        "raw-duplicate-id-model-mode": '{"jsonrpc":"2.0","id":__ID__,"result":{"configOptions":[{"id":"model","id":"mode","type":"boolean","currentValue":true}]}}',
        "raw-escaped-id-collision-lower": r'{"jsonrpc":"2.0","id":__ID__,"result":{"configOptions":[{"\u0069d":"model","id":"mode","type":"boolean","currentValue":true}]}}',
        "raw-escaped-id-collision-upper": r'{"jsonrpc":"2.0","id":__ID__,"result":{"configOptions":[{"id":"model","\u0049d":"mode","type":"boolean","currentValue":true}]}}',
        "raw-case-colliding-category": '{"jsonrpc":"2.0","id":__ID__,"result":{"configOptions":[{"id":"mode","category":"model","CATEGORY":"mode","type":"boolean","currentValue":true}]}}',
        "raw-noncanonical-id-case": '{"jsonrpc":"2.0","id":__ID__,"result":{"configOptions":[{"ID":"mode","type":"boolean","currentValue":true}]}}',
        "raw-noncanonical-configoptions-case": '{"jsonrpc":"2.0","id":__ID__,"result":{"ConfigOptions":[{"id":"mode","type":"boolean","currentValue":true}]}}',
        "raw-duplicate-configoptions": '{"jsonrpc":"2.0","id":__ID__,"result":{"configOptions":[{"id":"model","type":"boolean","currentValue":true}],"configOptions":[{"id":"mode","type":"boolean","currentValue":true}]}}',
        "raw-case-colliding-configoptions": '{"jsonrpc":"2.0","id":__ID__,"result":{"configOptions":[{"id":"model","type":"boolean","currentValue":true}],"ConfigOptions":[{"id":"mode","type":"boolean","currentValue":true}]}}',
        "raw-duplicate-outer-result": '{"jsonrpc":"2.0","id":__ID__,"result":{"configOptions":[{"id":"model","type":"boolean","currentValue":true}]},"result":{"configOptions":[{"id":"mode","type":"boolean","currentValue":true}]}}',
        "raw-case-colliding-outer-result": '{"jsonrpc":"2.0","id":__ID__,"result":{"configOptions":[{"id":"model","type":"boolean","currentValue":true}]},"Result":{"configOptions":[{"id":"mode","type":"boolean","currentValue":true}]}}',
        "raw-nested-case-colliding-group": '{"jsonrpc":"2.0","id":__ID__,"result":{"configOptions":[{"id":"mode","type":"select","currentValue":"auto","options":[{"group":false,"GROUP":"modes","options":[{"value":"auto"}]}]}]}}',
        "raw-nested-case-colliding-value": '{"jsonrpc":"2.0","id":__ID__,"result":{"configOptions":[{"id":"mode","type":"select","currentValue":"auto","options":[{"group":"modes","options":[{"value":"bad","VALUE":"auto"}]}]}]}}',
        "raw-nested-unicode-fold-options": r'{"jsonrpc":"2.0","id":__ID__,"result":{"configOptions":[{"id":"mode","type":"select","currentValue":"auto","option\u017f":[{"value":"bad"}],"options":[{"value":"auto"}]}]}}',
        "raw-nested-ambiguous-value-null-options": '{"jsonrpc":"2.0","id":__ID__,"result":{"configOptions":[{"id":"mode","type":"select","currentValue":"auto","options":[{"value":"auto","options":null}]}]}}',
        "raw-unpaired-surrogates-select": r'{"jsonrpc":"2.0","id":__ID__,"result":{"configOptions":[{"id":"mode","type":"select","currentValue":"\ud800","options":[{"value":"\udc00"}]}]}}',
        "raw-unpaired-high-surrogate-tail": r'{"jsonrpc":"2.0","id":__ID__,"result":{"configOptions":[{"id":"mode","type":"select","currentValue":"\ud800a","options":[{"value":"\ud801a"}]}]}}',
        "raw-unpaired-surrogate-escaped-backslash": r'{"jsonrpc":"2.0","id":__ID__,"result":{"configOptions":[{"id":"mode","type":"select","currentValue":"\ud83d\\ude00","options":[{"value":"\ud83e\\ude00"}]}]}}',
        "raw-reversed-surrogate-pair": r'{"jsonrpc":"2.0","id":__ID__,"result":{"configOptions":[{"id":"mode","type":"select","currentValue":"\ude00\ud83d","options":[{"value":"\udc00\ud800"}]}]}}',
        "raw-frame-error-null": '{"jsonrpc":"2.0","id":__ID__,"error":null,"result":{"configOptions":[{"id":"mode","type":"boolean","currentValue":true}]}}',
        "raw-frame-method-null": '{"jsonrpc":"2.0","id":__ID__,"method":null,"result":{"configOptions":[{"id":"mode","type":"boolean","currentValue":true}]}}',
        "raw-frame-method-empty": '{"jsonrpc":"2.0","id":__ID__,"method":"","result":{"configOptions":[{"id":"mode","type":"boolean","currentValue":true}]}}',
        "raw-frame-params-null": '{"jsonrpc":"2.0","id":__ID__,"params":null,"result":{"configOptions":[{"id":"mode","type":"boolean","currentValue":true}]}}',
        "raw-frame-params-object": '{"jsonrpc":"2.0","id":__ID__,"params":{},"result":{"configOptions":[{"id":"mode","type":"boolean","currentValue":true}]}}',
        "raw-load-sessionid-null": '{"jsonrpc":"2.0","id":__ID__,"result":{"sessionId":null,"configOptions":[{"id":"mode","type":"boolean","currentValue":true}]}}',
        "raw-load-sessionid-empty": '{"jsonrpc":"2.0","id":__ID__,"result":{"sessionId":"","configOptions":[{"id":"mode","type":"boolean","currentValue":true}]}}',
        "raw-boolean-empty-options": '{"jsonrpc":"2.0","id":__ID__,"result":{"configOptions":[{"id":"mode","type":"boolean","currentValue":true,"options":[]}]}}',
        "raw-group-value-null": '{"jsonrpc":"2.0","id":__ID__,"result":{"configOptions":[{"id":"mode","type":"select","currentValue":"auto","options":[{"group":"modes","value":null,"options":[{"value":"auto"}]}]}]}}',
        "raw-group-value-empty": '{"jsonrpc":"2.0","id":__ID__,"result":{"configOptions":[{"id":"mode","type":"select","currentValue":"auto","options":[{"group":"modes","value":"","options":[{"value":"auto"}]}]}]}}',
        "valid-mode-only-with-meta-and-null-category": '{"jsonrpc":"2.0","id":__ID__,"_meta":{"frame":"ok"},"result":{"sessionId":"prev-sess","configOptions":[{"id":"mode","type":"boolean","category":null,"currentValue":true,"_meta":{"source":"acp"}}],"_meta":{"result":"ok"}}}',
        "valid-mode-only-with-valid-unicode-and-escapes": r'{"jsonrpc":"2.0","id":__ID__,"result":{"configOptions":[{"id":"mode","type":"select","currentValue":"\ufffd-\ud83d\ude00-\\ud800","options":[{"value":"\ufffd-\ud83d\ude00-\\ud800","name":"literal-\ufffd"}]}]}}',
        "ordinary-setup-noncanonical-model-succeeds": '{"jsonrpc":"2.0","id":__ID__,"result":{"configOptions":[{"ID":"model","type":"select","currentValue":"gpt-6.2-astra","options":[{"value":"gpt-6.2-astra"}]}]}}',
        "ordinary-setup-error-null-model-succeeds": '{"jsonrpc":"2.0","id":__ID__,"error":null,"result":{"configOptions":[{"id":"model","type":"select","currentValue":"gpt-6.2-astra","options":[{"value":"gpt-6.2-astra"}]}]}}',
    }
    raw = raw_cases.get(case_name)
    if raw is None:
        return None
    return raw.replace("__ID__", str(req_id))

def raw_bytes_session_response(req_id):
    rid = str(req_id).encode("ascii")
    if case_name == "raw-invalid-utf8-select":
        return b'{"jsonrpc":"2.0","id":' + rid + b',"result":{"configOptions":[{"id":"mode","type":"select","currentValue":"\xff","options":[{"value":"\xfe"}]}]}}\n'
    if case_name == "valid-mode-only-literal-ufffd":
        return b'{"jsonrpc":"2.0","id":' + rid + b',"result":{"configOptions":[{"id":"mode","type":"select","currentValue":"\xef\xbf\xbd","options":[{"value":"\xef\xbf\xbd"}]}]}}\n'
    if case_name == "ordinary-setup-invalid-utf8-meta-succeeds":
        return b'{"jsonrpc":"2.0","id":' + rid + b',"result":{"configOptions":[{"id":"model","type":"select","currentValue":"gpt-6.2-astra","options":[{"value":"gpt-6.2-astra"}],"_meta":{"raw":"\xff"}}]}}\n'
    return None

def initial_options():
    if case_name == "valid-mode-only-load":
        child = subprocess.Popen(
            [sys.executable, "-c", "import time; time.sleep(30)"],
            start_new_session=True,
            stdin=subprocess.DEVNULL,
            stdout=subprocess.DEVNULL,
            stderr=subprocess.DEVNULL,
        )
        Path("fixture-child-pids").write_text(f"{os.getpid()} {child.pid}", encoding="utf-8")
        return [mode_opt]
    if case_name == "valid-grouped-and-bool-new":
        return [
            {
                "id": "mode",
                "type": "select",
                "currentValue": "code",
                "options": [{"group": "modes", "name": "Modes", "options": [{"value": "code", "name": "Code"}]}],
            },
            {"id": "compaction", "type": "boolean", "currentValue": True},
        ]
    if case_name == "empty-options":
        return []
    if case_name == "null-options":
        return None
    if case_name == "malformed-null-entry":
        return [None]
    if case_name == "malformed-empty-object":
        return [{}]
    if case_name == "malformed-unknown-type":
        return [{"id": "mode", "type": "text", "currentValue": "auto"}]
    if case_name == "malformed-select-empty-options":
        return [{"id": "mode", "type": "select", "currentValue": "auto", "options": []}]
    if case_name == "malformed-select-current-not-offered":
        return [{"id": "mode", "type": "select", "currentValue": "ghost", "options": [{"value": "auto"}]}]
    if case_name == "malformed-boolean-non-bool":
        return [{"id": "compaction", "type": "boolean", "currentValue": "true"}]
    if case_name == "malformed-duplicate-ids":
        return [mode_opt, {"id": "mode", "type": "boolean", "currentValue": True}]
    if case_name == "malformed-group-non-string":
        return [{"id": "mode", "type": "select", "currentValue": "auto", "options": [{"group": False, "options": [{"value": "auto"}]}]}]
    if case_name == "malformed-group-missing":
        return [{"id": "mode", "type": "select", "currentValue": "auto", "options": [{"options": [{"value": "auto"}]}]}]
    if case_name == "malformed-group-empty":
        return [{"id": "mode", "type": "select", "currentValue": "auto", "options": [{"group": "", "options": [{"value": "auto"}]}]}]
    if case_name == "malformed-ambiguous-flat-with-group":
        return [{"id": "mode", "type": "select", "currentValue": "auto", "options": [{"value": "auto", "group": "modes"}]}]
    if case_name == "malformed-ambiguous-flat-with-options":
        return [{"id": "mode", "type": "select", "currentValue": "auto", "options": [{"value": "auto", "options": []}]}]
    if case_name == "malformed-mixed-flat-and-group":
        return [{"id": "mode", "type": "select", "currentValue": "auto", "options": [
            {"value": "auto"},
            {"group": "modes", "options": [{"value": "manual"}]},
        ]}]
    if case_name == "malformed-duplicate-group-ids":
        return [{"id": "mode", "type": "select", "currentValue": "auto", "options": [
            {"group": "modes", "options": [{"value": "auto"}]},
            {"group": "modes", "options": [{"value": "manual"}]},
        ]}]
    if case_name == "malformed-nested-group-child":
        return [{"id": "mode", "type": "select", "currentValue": "auto", "options": [
            {"group": "modes", "options": [{"value": "auto", "options": [{"value": "nested"}]}]},
        ]}]
    if case_name == "model-value-unavailable":
        return [
            {"id": "model", "type": "select", "category": "model", "currentValue": "other", "options": [{"value": "other"}]},
            mode_opt,
        ]
    if case_name == "model-category-value-unavailable":
        return [
            {"id": "engine", "type": "select", "category": "model", "currentValue": "other", "options": [{"value": "other"}]},
            mode_opt,
        ]
    if case_name == "unusable-model-id-boolean":
        return [{"id": "model", "type": "boolean", "currentValue": True}, mode_opt]
    if case_name == "unusable-model-category-boolean":
        return [{"id": "engine", "category": "model", "type": "boolean", "currentValue": True}, mode_opt]
    if case_name == "unusable-model-empty-options":
        return [{"id": "model", "type": "select", "currentValue": "x", "options": []}, mode_opt]
    if case_name in ("ordinary-init-error-null-succeeds", "level-missing-after-model", "model-missing-after-set-config", "rpc-error-set-config", "load-empty-options-then-new-valid-succeeds"):
        return [
            {"id": "model", "type": "select", "category": "model", "currentValue": model_val, "options": [{"value": model}, {"value": "other"}]},
            mode_opt,
        ]
    if case_name in (
        "load-rpc-auth-error-then-new-mode-only",
        "load-rpc-error-then-new-mode-only",
        "load-wire-error-then-new-mode-only",
        "load-empty-options-then-new-mode-only",
        "clean-new-no-load-capability-mode-only",
        "init-error-null-load",
        "init-error-null-new",
        "init-noncanonical-version",
        "init-null-load-capability",
    ):
        return [mode_opt]
    raise AssertionError(case_name)

for line in sys.stdin:
    call = json.loads(line)
    m = call["method"]
    if m == "initialize":
        load_cap = case_name not in ("clean-new-no-load-capability-mode-only", "init-error-null-new")
        result = {"protocolVersion": 1, "agentCapabilities": {"loadSession": load_cap}}
        response = {"id": call["id"], "result": result}
        if case_name in ("init-error-null-load", "init-error-null-new", "ordinary-init-error-null-succeeds"):
            response["error"] = None
        elif case_name == "init-noncanonical-version":
            result["ProtocolVersion"] = result.pop("protocolVersion")
        elif case_name == "init-null-load-capability":
            result["agentCapabilities"]["loadSession"] = None
        send(response)
    elif m in ("session/load", "session/new"):
        if case_name in ("setup-timeout", "setup-cancel"):
            Path("in-session").touch()
            time.sleep(30)
        if m == "session/load":
            if case_name == "load-rpc-auth-error-then-new-mode-only":
                send({"id": call["id"], "error": {"code": -32000, "message": "Authentication required"}})
                continue
            if case_name == "load-rpc-error-then-new-mode-only":
                send({"id": call["id"], "error": {"code": -32602, "message": "session unavailable"}})
                continue
            if case_name == "load-wire-error-then-new-mode-only":
                print("not-valid-json", flush=True)
                continue
            if case_name in ("load-empty-options-then-new-mode-only", "load-empty-options-then-new-valid-succeeds"):
                send({"id": call["id"], "result": {"configOptions": []}})
                continue
        if case_name == "rpc-auth-error":
            send({"id": call["id"], "error": {"code": -32000, "message": "Authentication required"}})
            continue
        raw_bytes = raw_bytes_session_response(call["id"])
        if raw_bytes is not None:
            sys.stdout.buffer.write(raw_bytes)
            sys.stdout.buffer.flush()
            continue
        raw_resp = raw_session_response(call["id"])
        if raw_resp is not None:
            print(raw_resp, flush=True)
            continue
        session_id = call["params"].get("sessionId") or "sess-new"
        opts = initial_options()
        res = {} if opts is None else {"configOptions": opts}
        if m == "session/new":
            res["sessionId"] = session_id
        send({"id": call["id"], "result": res})
    elif m == "session/set_config_option":
        if case_name == "rpc-error-set-config":
            send({"id": call["id"], "error": {"code": -32602, "message": "invalid option"}})
            continue
        model_val = call["params"]["value"]
        if case_name == "model-missing-after-set-config":
            send({"id": call["id"], "result": {"configOptions": [mode_opt]}})
            continue
        if case_name in ("ordinary-setup-noncanonical-model-succeeds", "ordinary-setup-error-null-model-succeeds"):
            print(raw_session_response(call["id"]), flush=True)
            continue
        if case_name == "ordinary-setup-invalid-utf8-meta-succeeds":
            sys.stdout.buffer.write(raw_bytes_session_response(call["id"]))
            sys.stdout.buffer.flush()
            continue
        send({"id": call["id"], "result": {"configOptions": initial_options()}})
    elif m == "session/prompt":
        Path("unexpected-prompt").touch()
        send({"id": call["id"], "result": {"stopReason": "end_turn"}})
`

func writeMissingModelFixture(t *testing.T) (string, string) {
	t.Helper()
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(t.TempDir(), "missing_model_agent.py")
	if err := os.WriteFile(script, []byte(missingModelFixtureAgent), 0o600); err != nil {
		t.Fatal(err)
	}
	return python, script
}

func TestMissingModelOptionClassificationAndExclusions(t *testing.T) {
	python, script := writeMissingModelFixture(t)
	cases := []struct {
		name           string
		prevSession    string
		withLevel      bool
		wantMissing    bool
		wantFailure    string
		wantErrSubstr  string
		checkReapedPID bool
	}{
		{
			name:           "valid-mode-only-load",
			prevSession:    "prev-sess",
			withLevel:      true,
			wantMissing:    true,
			wantFailure:    FailureConfig,
			wantErrSubstr:  "omitted model selection option",
			checkReapedPID: true,
		},
		{
			name:          "valid-grouped-and-bool-new",
			wantMissing:   true,
			wantFailure:   FailureConfig,
			wantErrSubstr: "omitted model selection option",
		},
		{name: "empty-options", prevSession: "prev-sess", wantFailure: FailureConfig, wantErrSubstr: "value is unavailable"},
		{name: "null-options", prevSession: "prev-sess", wantFailure: FailureConfig, wantErrSubstr: "value is unavailable"},
		{name: "malformed-null-entry", wantFailure: FailureConfig, wantErrSubstr: "value is unavailable"},
		{name: "malformed-empty-object", wantFailure: FailureConfig, wantErrSubstr: "value is unavailable"},
		{name: "malformed-unknown-type", wantFailure: FailureConfig, wantErrSubstr: "value is unavailable"},
		{name: "malformed-select-empty-options", wantFailure: FailureConfig, wantErrSubstr: "value is unavailable"},
		{name: "malformed-select-current-not-offered", wantFailure: FailureConfig, wantErrSubstr: "value is unavailable"},
		{name: "malformed-boolean-non-bool", wantFailure: FailureConfig, wantErrSubstr: "value is unavailable"},
		{name: "malformed-duplicate-ids", wantFailure: FailureConfig, wantErrSubstr: "value is unavailable"},
		{name: "malformed-group-non-string", wantFailure: FailureConfig, wantErrSubstr: "value is unavailable"},
		{name: "malformed-group-missing", wantFailure: FailureConfig, wantErrSubstr: "value is unavailable"},
		{name: "malformed-group-empty", wantFailure: FailureConfig, wantErrSubstr: "value is unavailable"},
		{name: "malformed-ambiguous-flat-with-group", wantFailure: FailureConfig, wantErrSubstr: "value is unavailable"},
		{name: "malformed-ambiguous-flat-with-options", wantFailure: FailureConfig, wantErrSubstr: "value is unavailable"},
		{name: "malformed-mixed-flat-and-group", wantFailure: FailureConfig, wantErrSubstr: "value is unavailable"},
		{name: "malformed-duplicate-group-ids", wantFailure: FailureConfig, wantErrSubstr: "value is unavailable"},
		{name: "malformed-nested-group-child", wantFailure: FailureConfig, wantErrSubstr: "value is unavailable"},
		{name: "model-value-unavailable", wantFailure: FailureConfig, wantErrSubstr: "configured model value is unavailable"},
		{name: "model-category-value-unavailable", wantFailure: FailureConfig, wantErrSubstr: "configured engine value is unavailable"},
		{name: "unusable-model-id-boolean", wantFailure: FailureConfig, wantErrSubstr: "configured model value is unavailable"},
		{name: "unusable-model-category-boolean", wantFailure: FailureConfig, wantErrSubstr: "configured model value is unavailable"},
		{name: "unusable-model-empty-options", wantFailure: FailureConfig, wantErrSubstr: "configured model value is unavailable"},
		{name: "level-missing-after-model", withLevel: true, wantFailure: FailureConfig, wantErrSubstr: "configured reasoning_effort value is unavailable"},
		{name: "model-missing-after-set-config", wantFailure: FailureConfig, wantErrSubstr: "adapter did not confirm configured model"},
		{name: "rpc-auth-error", wantFailure: FailureSession, wantErrSubstr: "ACP code -32000"},
		{name: "rpc-error-set-config", wantFailure: FailureConfig, wantErrSubstr: "ACP code -32602"},
		{name: "load-rpc-auth-error-then-new-mode-only", prevSession: "prev-sess", wantMissing: false, wantFailure: FailureConfig, wantErrSubstr: "omitted model selection option"},
		{name: "load-rpc-error-then-new-mode-only", prevSession: "prev-sess", wantMissing: false, wantFailure: FailureConfig, wantErrSubstr: "omitted model selection option"},
		{name: "load-wire-error-then-new-mode-only", prevSession: "prev-sess", wantMissing: false, wantFailure: FailureConfig, wantErrSubstr: "omitted model selection option"},
		{name: "load-empty-options-then-new-mode-only", prevSession: "prev-sess", wantMissing: false, wantFailure: FailureConfig, wantErrSubstr: "omitted model selection option"},
		{name: "clean-new-no-load-capability-mode-only", prevSession: "prev-sess", wantMissing: true, wantFailure: FailureConfig, wantErrSubstr: "omitted model selection option"},
		{name: "valid-mode-only-with-meta-and-null-category", prevSession: "prev-sess", wantMissing: true, wantFailure: FailureConfig, wantErrSubstr: "omitted model selection option"},
		{name: "valid-mode-only-with-valid-unicode-and-escapes", prevSession: "prev-sess", wantMissing: true, wantFailure: FailureConfig, wantErrSubstr: "omitted model selection option"},
		{name: "valid-mode-only-literal-ufffd", prevSession: "prev-sess", wantMissing: true, wantFailure: FailureConfig, wantErrSubstr: "omitted model selection option"},
		{name: "raw-invalid-utf8-select", prevSession: "prev-sess", wantFailure: FailureConfig, wantErrSubstr: "configured model value is unavailable"},
		{name: "raw-unpaired-surrogates-select", prevSession: "prev-sess", wantFailure: FailureConfig, wantErrSubstr: "configured model value is unavailable"},
		{name: "raw-unpaired-high-surrogate-tail", prevSession: "prev-sess", wantFailure: FailureConfig, wantErrSubstr: "configured model value is unavailable"},
		{name: "raw-unpaired-surrogate-escaped-backslash", prevSession: "prev-sess", wantFailure: FailureConfig, wantErrSubstr: "configured model value is unavailable"},
		{name: "raw-reversed-surrogate-pair", prevSession: "prev-sess", wantFailure: FailureConfig, wantErrSubstr: "configured model value is unavailable"},
		{name: "init-error-null-load", prevSession: "prev-sess", wantFailure: FailureConfig, wantErrSubstr: "configured model value is unavailable"},
		{name: "init-error-null-new", prevSession: "prev-sess", wantFailure: FailureConfig, wantErrSubstr: "configured model value is unavailable"},
		{name: "init-noncanonical-version", prevSession: "prev-sess", wantFailure: FailureConfig, wantErrSubstr: "configured model value is unavailable"},
		{name: "init-null-load-capability", prevSession: "prev-sess", wantFailure: FailureConfig, wantErrSubstr: "configured model value is unavailable"},
		{name: "raw-frame-error-null", prevSession: "prev-sess", wantFailure: FailureConfig, wantErrSubstr: "configured model value is unavailable"},
		{name: "raw-frame-method-null", prevSession: "prev-sess", wantFailure: FailureConfig, wantErrSubstr: "configured model value is unavailable"},
		{name: "raw-frame-method-empty", prevSession: "prev-sess", wantFailure: FailureConfig, wantErrSubstr: "configured model value is unavailable"},
		{name: "raw-frame-params-null", prevSession: "prev-sess", wantFailure: FailureConfig, wantErrSubstr: "configured model value is unavailable"},
		{name: "raw-frame-params-object", prevSession: "prev-sess", wantFailure: FailureConfig, wantErrSubstr: "configured model value is unavailable"},
		{name: "raw-load-sessionid-null", prevSession: "prev-sess", wantFailure: FailureConfig, wantErrSubstr: "configured model value is unavailable"},
		{name: "raw-load-sessionid-empty", prevSession: "prev-sess", wantFailure: FailureConfig, wantErrSubstr: "configured model value is unavailable"},
		{name: "raw-boolean-empty-options", prevSession: "prev-sess", wantFailure: FailureConfig, wantErrSubstr: "configured model value is unavailable"},
		{name: "raw-group-value-null", prevSession: "prev-sess", wantFailure: FailureConfig, wantErrSubstr: "configured model value is unavailable"},
		{name: "raw-group-value-empty", prevSession: "prev-sess", wantFailure: FailureConfig, wantErrSubstr: "configured model value is unavailable"},
		{name: "raw-case-colliding-id-model-mode", prevSession: "prev-sess", wantFailure: FailureConfig, wantErrSubstr: "configured model value is unavailable"},
		{name: "raw-new-case-colliding-id-model-mode", wantFailure: FailureConfig, wantErrSubstr: "configured model value is unavailable"},
		{name: "raw-duplicate-id-model-mode", prevSession: "prev-sess", wantFailure: FailureConfig, wantErrSubstr: "configured model value is unavailable"},
		{name: "raw-escaped-id-collision-lower", prevSession: "prev-sess", wantFailure: FailureConfig, wantErrSubstr: "configured model value is unavailable"},
		{name: "raw-escaped-id-collision-upper", prevSession: "prev-sess", wantFailure: FailureConfig, wantErrSubstr: "configured model value is unavailable"},
		{name: "raw-case-colliding-category", prevSession: "prev-sess", wantFailure: FailureConfig, wantErrSubstr: "configured model value is unavailable"},
		{name: "raw-noncanonical-id-case", prevSession: "prev-sess", wantFailure: FailureConfig, wantErrSubstr: "configured model value is unavailable"},
		{name: "raw-noncanonical-configoptions-case", prevSession: "prev-sess", wantFailure: FailureConfig, wantErrSubstr: "configured model value is unavailable"},
		{name: "raw-duplicate-configoptions", prevSession: "prev-sess", wantFailure: FailureConfig, wantErrSubstr: "configured model value is unavailable"},
		{name: "raw-case-colliding-configoptions", prevSession: "prev-sess", wantFailure: FailureConfig, wantErrSubstr: "configured model value is unavailable"},
		{name: "raw-duplicate-outer-result", prevSession: "prev-sess", wantFailure: FailureConfig, wantErrSubstr: "configured model value is unavailable"},
		{name: "raw-case-colliding-outer-result", prevSession: "prev-sess", wantFailure: FailureConfig, wantErrSubstr: "configured model value is unavailable"},
		{name: "raw-nested-case-colliding-group", prevSession: "prev-sess", wantFailure: FailureConfig, wantErrSubstr: "configured model value is unavailable"},
		{name: "raw-nested-case-colliding-value", prevSession: "prev-sess", wantFailure: FailureConfig, wantErrSubstr: "configured model value is unavailable"},
		{name: "raw-nested-unicode-fold-options", prevSession: "prev-sess", wantFailure: FailureConfig, wantErrSubstr: "configured model value is unavailable"},
		{name: "raw-nested-ambiguous-value-null-options", prevSession: "prev-sess", wantFailure: FailureConfig, wantErrSubstr: "configured model value is unavailable"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ws := t.TempDir()
			profile := Profile{
				Command: []string{python, script, tc.name},
				Home:    t.TempDir(),
				Model:   "gpt-6.2-astra",
			}
			if tc.withLevel {
				profile.Level = &Level{ID: "reasoning_effort", Value: "high"}
			}
			var beforePromptCalled bool
			turn := Turn{
				Profile:         profile,
				Workspace:       ws,
				Participant:     "coordinator",
				PreviousSession: tc.prevSession,
				Prompt:          "fixture",
				Artelctl:        "/usr/bin/artelctl",
				BeforePrompt: func(string, SessionInfo) error {
					beforePromptCalled = true
					return nil
				},
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			obs, err := Run(ctx, turn)
			if err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
			if obs.SetupMissingModelOption != tc.wantMissing {
				t.Fatalf("SetupMissingModelOption=%v want %v (obs=%+v err=%v)", obs.SetupMissingModelOption, tc.wantMissing, obs, err)
			}
			if obs.SetupRetryable {
				t.Fatalf("SetupRetryable unexpectedly true for %s (obs=%+v)", tc.name, obs)
			}
			if obs.FailureKind != tc.wantFailure {
				t.Fatalf("FailureKind=%q want %q (err=%v)", obs.FailureKind, tc.wantFailure, err)
			}
			if obs.PromptStarted || beforePromptCalled {
				t.Fatalf("unexpected prompt start for %s: PromptStarted=%v beforePromptCalled=%v", tc.name, obs.PromptStarted, beforePromptCalled)
			}
			if !strings.Contains(err.Error(), tc.wantErrSubstr) {
				t.Fatalf("err=%q want substring %q", err.Error(), tc.wantErrSubstr)
			}
			if _, statErr := os.Stat(filepath.Join(ws, "unexpected-prompt")); !os.IsNotExist(statErr) {
				t.Fatalf("adapter unexpectedly received session/prompt")
			}
			if tc.checkReapedPID {
				data, readErr := os.ReadFile(filepath.Join(ws, "fixture-child-pids")) // #nosec G304 -- Temp test workspace.
				if readErr != nil {
					t.Fatal(readErr)
				}
				for _, field := range strings.Fields(string(data)) {
					pid, convErr := strconv.Atoi(field)
					if convErr != nil || pid <= 0 || !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
						t.Fatalf("child process %q survived cleanup after missing model option", field)
					}
				}
			}
		})
	}
}

func TestSessionLoadFallbackStillSucceedsWhenNewReturnsFullOptions(t *testing.T) {
	python, script := writeMissingModelFixture(t)
	ws := t.TempDir()
	var beforePromptSession string
	turn := Turn{
		Profile:         Profile{Command: []string{python, script, "load-empty-options-then-new-valid-succeeds"}, Home: t.TempDir(), Model: "gpt-6.2-astra"},
		Workspace:       ws,
		Participant:     "coordinator",
		PreviousSession: "prev-sess",
		Prompt:          "fixture",
		Artelctl:        "/usr/bin/artelctl",
		BeforePrompt: func(sessionID string, _ SessionInfo) error {
			beforePromptSession = sessionID
			return nil
		},
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	obs, err := Run(ctx, turn)
	if err != nil {
		t.Fatalf("expected same-process load->new fallback with valid options to succeed, got err=%v obs=%+v", err, obs)
	}
	if obs.SessionReused || !obs.PromptStarted || !obs.PromptFinished || beforePromptSession != "sess-new" {
		t.Fatalf("unexpected fallback success observation: obs=%+v session=%q", obs, beforePromptSession)
	}
}

func TestOrdinarySetupUnchangedByStrictMissingModelJSONCheck(t *testing.T) {
	python, script := writeMissingModelFixture(t)
	for _, caseName := range []string{
		"ordinary-init-error-null-succeeds",
		"ordinary-setup-noncanonical-model-succeeds",
		"ordinary-setup-error-null-model-succeeds",
		"ordinary-setup-invalid-utf8-meta-succeeds",
	} {
		t.Run(caseName, func(t *testing.T) {
			ws := t.TempDir()
			var beforePromptSession string
			turn := Turn{
				Profile:         Profile{Command: []string{python, script, caseName}, Home: t.TempDir(), Model: "gpt-6.2-astra"},
				Workspace:       ws,
				Participant:     "coordinator",
				PreviousSession: "prev-sess",
				Prompt:          "fixture",
				Artelctl:        "/usr/bin/artelctl",
				BeforePrompt: func(sessionID string, _ SessionInfo) error {
					beforePromptSession = sessionID
					return nil
				},
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			obs, err := Run(ctx, turn)
			if err != nil {
				t.Fatalf("expected ordinary setup (%s) to remain unaffected, got err=%v obs=%+v", caseName, err, obs)
			}
			if !obs.SessionReused || !obs.PromptStarted || !obs.PromptFinished || beforePromptSession != "prev-sess" {
				t.Fatalf("unexpected ordinary setup observation (%s): obs=%+v session=%q", caseName, obs, beforePromptSession)
			}
		})
	}
}

func TestMissingModelOptionNeverSetOnSetupTimeoutOrCancel(t *testing.T) {
	python, script := writeMissingModelFixture(t)
	t.Run("timeout", func(t *testing.T) {
		ws := t.TempDir()
		turn := Turn{
			Profile:     Profile{Command: []string{python, script, "setup-timeout"}, Home: t.TempDir(), Model: "gpt-6.2-astra"},
			Workspace:   ws,
			Participant: "coordinator",
			Prompt:      "fixture",
			Artelctl:    "/usr/bin/artelctl",
		}
		ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
		defer cancel()
		obs, err := Run(ctx, turn)
		if err == nil || obs.FailureKind != FailureTimeout || obs.SetupMissingModelOption || obs.SetupRetryable {
			t.Fatalf("unexpected setup timeout outcome: obs=%+v err=%v", obs, err)
		}
	})
	t.Run("cancel", func(t *testing.T) {
		ws := t.TempDir()
		turn := Turn{
			Profile:     Profile{Command: []string{python, script, "setup-cancel"}, Home: t.TempDir(), Model: "gpt-6.2-astra"},
			Workspace:   ws,
			Participant: "coordinator",
			Prompt:      "fixture",
			Artelctl:    "/usr/bin/artelctl",
		}
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		go func() {
			for range 200 {
				if _, err := os.Stat(filepath.Join(ws, "in-session")); err == nil {
					cancel()
					return
				}
				time.Sleep(10 * time.Millisecond)
			}
			cancel()
		}()
		obs, err := Run(ctx, turn)
		if err == nil || obs.SetupMissingModelOption || obs.SetupRetryable {
			t.Fatalf("unexpected setup cancel outcome: obs=%+v err=%v", obs, err)
		}
	})
}

func TestFinalizeSupervisedTurnMissingModelStatusCancelAndDeadline(t *testing.T) {
	statusChan := func(raw string) <-chan pipeReadResult {
		ch := make(chan pipeReadResult, 1)
		ch <- pipeReadResult{data: []byte(raw)}
		return ch
	}
	cases := []struct {
		name          string
		obs           TurnObservation
		res           error
		cleaned       bool
		statusJSON    string
		ctxErr        error
		wantMissing   bool
		wantRetryable bool
		wantFailure   string
		wantErrSubstr string
	}{
		{
			name:          "permanent_exit_78_after_mode_only_disables_retry",
			obs:           TurnObservation{FailureKind: FailureConfig, SetupMissingModelOption: true},
			res:           errMissingModelOption,
			cleaned:       true,
			statusJSON:    `{"exit_code":78,"signaled":false}`,
			wantFailure:   FailureConfig,
			wantErrSubstr: "code 78",
		},
		{
			name:          "permanent_exit_1_after_mode_only_disables_retry",
			obs:           TurnObservation{FailureKind: FailureConfig, SetupMissingModelOption: true},
			res:           errMissingModelOption,
			cleaned:       true,
			statusJSON:    `{"exit_code":1,"signaled":false}`,
			wantFailure:   FailureConfig,
			wantErrSubstr: "code 1",
		},
		{
			name:        "malformed_supervisor_status_fails_closed",
			obs:         TurnObservation{FailureKind: FailureConfig, SetupMissingModelOption: true},
			res:         errMissingModelOption,
			cleaned:     true,
			statusJSON:  "not-json",
			wantFailure: FailureConfig,
		},
		{
			name:        "normal_forced_kill_preserves_missing_model_retry",
			obs:         TurnObservation{FailureKind: FailureConfig, SetupMissingModelOption: true},
			res:         errMissingModelOption,
			cleaned:     true,
			statusJSON:  `{"exit_code":-1,"signaled":true}`,
			wantMissing: true,
			wantFailure: FailureConfig,
		},
		{
			name:        "normal_clean_eof_preserves_missing_model_retry",
			obs:         TurnObservation{FailureKind: FailureConfig, SetupMissingModelOption: true},
			res:         errMissingModelOption,
			cleaned:     true,
			statusJSON:  `{"exit_code":0,"signaled":false}`,
			wantMissing: true,
			wantFailure: FailureConfig,
		},
		{
			name:        "cleanup_failure_clears_missing_model_retry",
			obs:         TurnObservation{FailureKind: FailureConfig, SetupMissingModelOption: true},
			res:         ErrCleanupPending,
			cleaned:     false,
			wantFailure: FailureConfig,
		},
		{
			name:        "already_classified_missing_model_cleared_on_cancel",
			obs:         TurnObservation{FailureKind: FailureConfig, SetupMissingModelOption: true},
			res:         errMissingModelOption,
			cleaned:     true,
			statusJSON:  `{"exit_code":-1,"signaled":true}`,
			ctxErr:      context.Canceled,
			wantFailure: FailureConfig,
		},
		{
			name:        "already_classified_missing_model_cleared_on_deadline",
			obs:         TurnObservation{FailureKind: FailureConfig, SetupMissingModelOption: true},
			res:         errMissingModelOption,
			cleaned:     true,
			statusJSON:  `{"exit_code":-1,"signaled":true}`,
			ctxErr:      context.DeadlineExceeded,
			wantFailure: FailureTimeout,
		},
		{
			name:          "independent_tempfail_semantics_preserved",
			obs:           TurnObservation{FailureKind: FailureInit, setupTransportClosed: true},
			res:           errTransportClosed,
			cleaned:       true,
			statusJSON:    `{"exit_code":75,"signaled":false}`,
			wantRetryable: true,
			wantFailure:   FailureInit,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			obs, res := tc.obs, tc.res
			var ch <-chan pipeReadResult
			if tc.cleaned {
				ch = statusChan(tc.statusJSON)
			}
			finalizeSupervisedTurn(&obs, &res, tc.cleaned, ch, tc.ctxErr)
			if obs.SetupMissingModelOption != tc.wantMissing || obs.SetupRetryable != tc.wantRetryable || obs.FailureKind != tc.wantFailure {
				t.Fatalf("unexpected finalized obs: got=%+v want(missing=%v retryable=%v failure=%q) err=%v", obs, tc.wantMissing, tc.wantRetryable, tc.wantFailure, res)
			}
			if tc.wantErrSubstr != "" && (res == nil || !strings.Contains(res.Error(), tc.wantErrSubstr)) {
				t.Fatalf("err=%v want substring %q", res, tc.wantErrSubstr)
			}
		})
	}
}

func TestFoldKeyMatchesEqualFold(t *testing.T) {
	for r := rune(0); r <= unicode.MaxRune; r++ {
		if !utf8.ValidRune(r) {
			continue
		}
		rep := canonicalFoldRune(r)
		if !strings.EqualFold(string(r), string(rep)) {
			t.Fatalf("canonicalFoldRune(%U)=%U does not EqualFold", r, rep)
		}
		if next := unicode.SimpleFold(r); canonicalFoldRune(next) != rep {
			t.Fatalf("SimpleFold(%U)=%U has different representative %U vs %U", r, next, canonicalFoldRune(next), rep)
		}
		if canonicalFoldRune(rep) != rep {
			t.Fatalf("canonicalFoldRune(%U)=%U is not idempotent", r, rep)
		}
	}
	if validStrictSessionFrameJSON([]byte(`{"jsonrpc":"2.0","id":2,"result":{"configOptions":[{"id":"mode","type":"boolean","currentValue":true,"_meta":{"k":1,"\u212a":2}}]}}`)) {
		t.Fatalf("expected Kelvin sign fold collision to be rejected")
	}
	if validStrictSessionFrameJSON([]byte(`{"jsonrpc":"2.0","id":2,"result":{"configOptions":[{"id":"mode","type":"boolean","currentValue":true,"_meta":{"\u03c3":1,"\u03c2":2}}]}}`)) {
		t.Fatalf("expected Greek sigma fold collision to be rejected")
	}
}
