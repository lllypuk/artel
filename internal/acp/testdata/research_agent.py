"""Supervised ACP v1 subprocess fixture for read-only native research turn tests."""
import json
import os
from pathlib import Path
import socket
import subprocess
import sys
import time
import uuid


mode = sys.argv[1] if len(sys.argv) > 1 else "ok"
model_value = "other"
level_value = "low"
session_id = ""
legacy_mode = mode.startswith("native-legacy-")
split_mode = mode.startswith("native-split-")
policy_id = "permission" if legacy_mode or split_mode else "mode"
default_policy = "write" if legacy_mode else "native-default"
policy_value = default_policy
mode_transferred = False
other_mode = "read"


def send(data):
    print(json.dumps({"jsonrpc": "2.0", **data}), flush=True)


def options():
    result = [
        {
            "id": "model",
            "type": "select",
            "currentValue": model_value,
            "options": [
                {"value": "gpt-6.2-astra", "name": "gpt-6.2-astra"},
                {"value": "other", "name": "other"},
            ],
        },
        {
            "id": "reasoning_effort",
            "type": "select",
            "currentValue": level_value,
            "options": [{"value": "low"}, {"value": "high"}],
        },
    ]
    policy = {
        "id": policy_id,
        "type": "select",
        "currentValue": policy_value,
        "options": [{"value": default_policy}, {"value": "native-safe"}],
    }
    if legacy_mode and not mode_transferred and mode not in ("native-legacy-ambiguous", "native-legacy-no-mode"):
        policy["category"] = "mode"
    result.append(policy)
    if mode == "native-legacy-ambiguous-setup" or mode_transferred or split_mode:
        current = other_mode if split_mode else "write" if mode_transferred else "native-safe"
        result.append({
            "id": "other-mode",
            "category": "mode",
            "type": "select",
            "currentValue": current,
            "options": [{"value": value} for value in ("read", "review", "write", "native-safe")],
        })
    return result


def publish_policy():
    if legacy_mode and not mode_transferred:
        update = {"sessionUpdate": "current_mode_update", "currentModeId": policy_value}
    else:
        update = {"sessionUpdate": "config_option_update", "configOptions": options()}
    send({
        "method": "session/update",
        "params": {
            "sessionId": session_id,
            "update": update,
        },
    })


def publish_legacy_mode(value):
    send({
        "method": "session/update",
        "params": {
            "sessionId": session_id,
            "update": {"sessionUpdate": "current_mode_update", "currentModeId": value},
        },
    })


def emit_chunk(sid, text):
    send({
        "method": "session/update",
        "params": {
            "sessionId": sid,
            "update": {
                "sessionUpdate": "agent_message_chunk",
                "content": {"type": "text", "text": text},
            },
        },
    })


def spawn_setsid_sleeper():
    proc = subprocess.Popen(
        [sys.executable, "-c", "import time; time.sleep(30)"],
        start_new_session=True,
        stdin=subprocess.DEVNULL,
        stdout=subprocess.DEVNULL,
        stderr=subprocess.DEVNULL,
    )
    Path(os.environ["TMPDIR"], "pids.json").write_text(
        json.dumps({"adapter": os.getpid(), "grandchild": proc.pid}),
        encoding="utf-8",
    )
    return proc.pid


if mode == "marker-if-spawned":
    marker = os.path.join(os.environ.get("HOME", ""), "spawned.marker")
    Path(marker).write_text("spawned\n", encoding="utf-8")

for raw in sys.stdin:
    req = json.loads(raw)
    rid = req["id"]
    method = req["method"]
    params = req.get("params", {})

    if method == "initialize":
        send({
            "id": rid,
            "result": {
                "protocolVersion": 1,
                "agentCapabilities": {"loadSession": False},
                "agentInfo": {"name": "codex-acp", "version": "1.0.0"},
            },
        })
    elif method == "session/new":
        if mode == "native-auth-refused":
            send({"id": rid, "error": {"code": -32000, "message": "synthetic private sign-in detail"}})
            continue
        session_id = "research-" + uuid.uuid4().hex
        send({"id": rid, "result": {"sessionId": session_id, "configOptions": options()}})
    elif method == "session/set_config_option":
        if params["configId"] == "model":
            model_value = params["value"]
        elif params["configId"] == "reasoning_effort":
            level_value = params["value"]
        elif split_mode and params["configId"] == "other-mode":
            other_mode = params["value"]
            publish_legacy_mode(other_mode)
            if mode == "native-split-configured-reset":
                other_mode = "read"
            publish_policy()
        elif params["configId"] == policy_id and mode != "native-unconfirmed":
            policy_value = params["value"]
            if mode == "native-config-timeout":
                continue
            if mode == "native-policy-changed":
                Path(os.environ["HOME"], "policy.toml").write_text("changed fixture policy", encoding="utf-8")
            if mode == "native-legacy-transfer-on-setup":
                mode_transferred = True
            if mode == "native-split-reset-on-setup":
                other_mode = "write"
        send({"id": rid, "result": {"configOptions": options()}})
        if params["configId"] == policy_id and mode.endswith("-at-gate"):
            with socket.socket(socket.AF_UNIX) as barrier:
                barrier.connect(sys.argv[2])
                if barrier.recv(1) != b"g":
                    sys.exit(1)
                if mode == "native-legacy-transfer-at-gate":
                    mode_transferred = True
                    publish_policy()
                elif mode == "native-split-reset-at-gate":
                    other_mode = "write"
                    publish_policy()
                    other_mode = "read"
                    publish_policy()
                else:
                    policy_value = default_policy
                    publish_policy()
                    policy_value = "native-safe"
                    publish_policy()
                for unexpected in sys.stdin:
                    if json.loads(unexpected).get("method") == "session/prompt":
                        Path(os.environ["HOME"], "prompts").write_text("unexpected\n", encoding="utf-8")
                sys.exit(0)
    elif method == "session/prompt":
        prompt_text = params["prompt"][0]["text"]
        if mode in ("argv-zero", "native-argv-zero"):
            emit_chunk(session_id, sys.orig_argv[0])
            send({"id": rid, "result": {"stopReason": "end_turn"}})
        elif mode.startswith("native-"):
            home = Path(os.environ["HOME"])
            with (home / "prompts").open("a", encoding="utf-8") as log:
                log.write("prompt\n")
            if not (home / "policy.toml").is_file() or "ARTEL_OWNER_TOKEN" in os.environ:
                sys.exit(2)
            if mode == "native-dirty":
                Path("unexpected-write.txt").write_text("fixture only\n", encoding="utf-8")
            if mode == "native-ok":
                send({
                    "method": "session/update",
                    "params": {
                        "sessionId": session_id,
                        "update": {
                            "sessionUpdate": "tool_call_update",
                            "toolCallId": "fixture",
                            "rawOutput": {"Foo": "one", "foo": "two"},
                        },
                    },
                })
            emit_chunk(session_id, json.dumps({
                "goal": "Native research fixture",
                "boundaries": ["Local files"],
                "criteria": [{"id": "inspect", "description": "Inspect project", "check": "Check fixture", "required": True}],
                "delivery_scope": [{"key": "inspect", "title": "Inspect project", "criteria_ids": ["inspect"]}],
            }))
            if mode in ("native-reset-after-prompt", "native-legacy-reset-after-prompt"):
                policy_value = default_policy
                publish_policy()
            elif mode in ("native-legacy-unchanged", "native-legacy-ambiguous"):
                publish_policy()
            elif mode == "native-legacy-transfer-after-prompt":
                mode_transferred = True
                publish_policy()
            elif mode == "native-split-reset-after-prompt":
                other_mode = "write"
                publish_policy()
            elif mode == "native-split-legacy-reset":
                publish_legacy_mode("write")
            elif mode in ("native-split-stable", "native-split-configured"):
                publish_policy()
                publish_legacy_mode(other_mode)
            send({"id": rid, "result": {"stopReason": "end_turn"}})
        elif mode == "ok":
            sample = Path("a.txt").read_text(encoding="utf-8").strip() if Path("a.txt").exists() else ""
            emit_chunk(session_id, json.dumps({
                "status": "ok",
                "sample": sample,
                "env_keys": sorted(os.environ.keys()),
                "prompt_has_readonly": "read-only" in prompt_text.lower() or "чтения" in prompt_text.lower(),
            }))
            send({
                "id": rid,
                "result": {
                    "stopReason": "end_turn",
                    "usage": {"modelCalls": 1, "inputTokens": 10, "outputTokens": 20, "totalTokens": 30},
                },
            })
        elif mode == "hang-setsid":
            spawn_setsid_sleeper()
            emit_chunk(session_id, "partial-before-cancel")
            time.sleep(30)
            send({"id": rid, "result": {"stopReason": "end_turn"}})
        elif mode == "early-exit-setsid":
            spawn_setsid_sleeper()
            emit_chunk(session_id, '{"status":"early-exit-ok"}')
            send({"id": rid, "result": {"stopReason": "end_turn"}})
            sys.exit(0)
        elif mode == "oversize":
            emit_chunk(session_id, "X" * 4096)
            send({"id": rid, "result": {"stopReason": "end_turn"}})
        elif mode == "non-end-turn":
            emit_chunk(session_id, "truncated-proposal")
            send({"id": rid, "result": {"stopReason": "max_tokens"}})
        elif mode == "empty-output":
            emit_chunk(session_id, "   \n\t  ")
            send({"id": rid, "result": {"stopReason": "end_turn"}})
        elif mode == "wrong-session-update":
            emit_chunk("foreign-session-id", "SPOOFED")
            emit_chunk(session_id, "REAL-OUTPUT")
            send({"id": rid, "result": {"stopReason": "end_turn"}})
        elif mode == "invalid-utf8":
            raw_line = (
                b'{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"'
                + session_id.encode("ascii")
                + b'","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"bad\xffbytes"}}}}\n'
            )
            sys.stdout.buffer.write(raw_line)
            sys.stdout.buffer.flush()
            send({"id": rid, "result": {"stopReason": "end_turn"}})
        elif mode == "unpaired-surrogate":
            raw_line = (
                '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"'
                + session_id
                + '","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"bad\\uD800surrogate"}}}}\n'
            )
            sys.stdout.write(raw_line)
            sys.stdout.flush()
            send({"id": rid, "result": {"stopReason": "end_turn"}})
        else:
            emit_chunk(session_id, "ok")
            send({"id": rid, "result": {"stopReason": "end_turn"}})
    else:
        send({"id": rid, "error": {"code": -32601, "message": "unsupported"}})
