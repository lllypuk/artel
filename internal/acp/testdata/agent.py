"""Controlled ACP v1 subprocess used only in temporary test workspaces."""
import json
import os
from pathlib import Path
import signal
import subprocess
import sys
import uuid


mode = sys.argv[1]
role = os.environ["ARTEL_ACP_PARTICIPANT"]
model = "gpt-6.2-astra" if role == "coordinator" else "gemini-pro-orchestrator-neon"
model_value = "other"
level_value = "low"
session_id = ""


def send(data):
    print(json.dumps({"jsonrpc": "2.0", **data}), flush=True)


def options():
    result = [{"id": "model", "type": "select", "currentValue": model_value,
               "options": [{"group": "models", "name": "Models",
                            "options": [{"value": model, "name": model}, {"value": "other", "name": "Other"}]}]}]
    if role == "coordinator" or model_value == "other":
        result.append({"id": "reasoning_effort" if role == "coordinator" else "thought_level",
                       "type": "select", "currentValue": level_value,
                       "options": [{"value": "low"}, {"value": "high"}]})
    return result


def cli(command, *args):
    return json.loads(subprocess.check_output(
        [os.environ["ARTEL_ACP_CLI"], "requests", command, "--endpoint",
         os.environ["ARTEL_ACP_ENDPOINT"], *args], text=True, timeout=5))


def pilot():
    request = cli("show")
    cards = cli("cards")["items"]
    messages = cli("channel")["items"]
    if role == "coordinator":
        if request["state"] == "todo":
            cli("start")
            cli("add-card", "--title", "Implement local fixture")
        elif cards[0]["state"] == "review":
            rev = cards[0]["revision"]
            assert Path("fixture-result.txt").read_text() == "orchard"
            assert rev == subprocess.check_output(["git", "rev-parse", "HEAD"], text=True).strip()
            cli("move", "--card", cards[0]["id"], "--state", "done",
                "--expected-version", str(cards[0]["version"]), "--reason", "checked fixture")
            cli("close", "--revision", rev, "--verification", "read orchard from fixture-result.txt")
        else:
            assert messages[-1]["recipient"] == role
            cli("message", "--recipient", messages[-1]["author"], "--text", "orchard")
    elif cards[0]["state"] == "planned":
        cli("move", "--card", role, "--state", "development", "--expected-version", "1")
        cli("message", "--recipient", "coordinator", "--text", "What value?")
    else:
        assert messages[-1]["recipient"] == role and messages[-1]["text"] == "orchard"
        # Exclusive creation will fail if the developer's submission is replayed.
        with open("fixture-result.txt", "x", encoding="utf-8") as result:
            result.write("orchard")
        subprocess.run(["git", "add", "fixture-result.txt"], check=True)
        subprocess.run(["git", "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid",
                        "commit", "-qm", "record fixture result"], check=True)
        rev = subprocess.check_output(["git", "rev-parse", "HEAD"], text=True).strip()
        cli("move", "--card", role, "--state", "review", "--expected-version",
            str(cards[0]["version"]), "--revision", rev)
        if mode == "interrupt-result":
            Path("result-handed-off").touch()
            signal.pause()


for line in sys.stdin:
    call = json.loads(line)
    method, params = call["method"], call["params"]
    if method == "initialize":
        assert params["protocolVersion"] == 1
        assert "ARTEL_OWNER_TOKEN" not in os.environ
        result = {"protocolVersion": 1, "agentCapabilities": {"loadSession": True}}
    elif method in ("session/new", "session/load"):
        assert params["cwd"] == os.getcwd() and params["mcpServers"] == []
        if method == "session/load":
            session_id = params["sessionId"]
            assert session_id.startswith(role + "-")
            result = {"configOptions": options()}
        else:
            session_id = role + "-" + str(uuid.uuid4())
            result = {"sessionId": session_id, "configOptions": options()}
    elif method == "session/set_config_option":
        assert params["sessionId"] == session_id
        if params["configId"] == "model":
            assert params["value"] == model
            if mode != "substitute":
                model_value = model
        else:
            assert params["configId"] == "reasoning_effort" and params["value"] == "high"
            level_value = "high"
            if mode == "reset-model":
                model_value = "other"
        result = {"configOptions": options()}
    elif method == "session/prompt":
        assert model_value == model and (role != "coordinator" or level_value == "high")
        assert params["sessionId"] == session_id
        Path("fixture-turns").open("a").write(json.dumps([role, session_id]) + "\n")
        if mode == "hang":
            signal.pause()
        if mode in ("pilot", "interrupt-result"):
            pilot()
        result = {"stopReason": "end_turn"}
    else:
        raise ValueError(method)
    send({"id": call["id"], "result": result})
