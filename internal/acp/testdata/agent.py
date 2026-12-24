#!/usr/bin/python3
"""Controlled ACP v1 subprocess used only in temporary test workspaces."""
import json
import os
from pathlib import Path
import signal
import subprocess
import sys
import time
import uuid


def _ro_send(data):
    print(json.dumps({"jsonrpc": "2.0", **data}), flush=True)


def _ro_options(model_val, level_val, sandbox_val):
    return [
        {
            "id": "model",
            "type": "select",
            "currentValue": model_val,
            "options": [
                {"value": "gpt-6.2-astra", "name": "gpt-6.2-astra"},
                {"value": "other", "name": "other"},
            ],
        },
        {
            "id": "reasoning_effort",
            "type": "select",
            "currentValue": level_val,
            "options": [{"value": "low"}, {"value": "high"}],
        },
        {
            "id": "mode",
            "type": "select",
            "currentValue": sandbox_val,
            "options": [
                {"value": "default"},
                {"value": "permission-profile:artel-research"},
            ],
        },
    ]


def _ro_check_native_research(sandbox_val):
    assert sandbox_val == "permission-profile:artel-research", f"unconfirmed sandbox option before prompt: {sandbox_val}"
    for forbidden_env in ("ARTEL_ACP_PARTICIPANT", "ARTEL_ACP_REQUEST", "ARTEL_ACP_CLI", "ARTEL_ACP_ENDPOINT", "ARTEL_OWNER_TOKEN"):
        assert forbidden_env not in os.environ, f"unexpected env in read_only mode: {forbidden_env}"
    assert Path(os.environ["HOME"], "policy.toml").is_file(), "missing native research policy file in HOME"
    readme = Path("README.txt").read_text(encoding="utf-8").strip().splitlines()
    readme_line = readme[0] if readme else "base"
    Path(os.environ["TMPDIR"], "research-probe.tmp").write_text("ok\n", encoding="utf-8")
    return readme_line


def _ro_build_proposal(prompt_text, readme_line):
    if "FAIL_AFTER_CLAIM_BAD_JSON" in prompt_text:
        return json.dumps({
            "goal": "RAW_ADAPTER_SECRET_SHOULD_NOT_LEAK",
            "extra_unexpected_field": True,
        })
    comment_marker = "Owner changes_requested comment:"
    if comment_marker in prompt_text:
        tail = prompt_text.split(comment_marker, 1)[1].strip()
        comment_line = tail.splitlines()[0].strip() if tail else ""
        assert comment_line, f"missing owner feedback in revision prompt: {prompt_text}"
        return json.dumps({
            "goal": "Revoke active and already-open user sessions on password reset",
            "boundaries": ["Local repository only; no remote push or deployment."],
            "criteria": [
                {
                    "id": "revoke-session",
                    "description": "Revoke active and already-open sessions immediately",
                    "check": f"Verify already-open session denied ({comment_line})",
                    "required": True,
                },
                {
                    "id": "audit-trail",
                    "description": "Record session revocation audit entry",
                    "check": "Verify audit log entry written after revocation",
                    "required": True,
                },
            ],
            "delivery_scope": [
                {
                    "key": "revoke-access",
                    "title": "Revoke active and open sessions",
                    "summary": "Invalidate live and already-open sessions on password reset",
                    "criteria_ids": ["revoke-session"],
                },
                {
                    "key": "audit-log",
                    "title": "Record revocation audit entry",
                    "summary": "Write audit log after session revocation completes",
                    "criteria_ids": ["audit-trail"],
                    "depends_on": ["revoke-access"],
                },
            ],
        })
    return json.dumps({
        "goal": "Revoke active user sessions on password reset",
        "boundaries": ["Local repository only; no remote push or deployment."],
        "criteria": [
            {
                "id": "revoke-session",
                "description": "Revoke active user sessions",
                "check": f"Verify new session denied against {readme_line}",
                "required": True,
            },
            {
                "id": "audit-trail",
                "description": "Record session revocation audit entry",
                "check": "Verify audit log entry written after revocation",
                "required": True,
            },
        ],
        "delivery_scope": [
            {
                "key": "revoke-access",
                "title": "Revoke active sessions",
                "summary": "Invalidate active sessions on password reset",
                "criteria_ids": ["revoke-session"],
            },
            {
                "key": "audit-log",
                "title": "Record revocation audit entry",
                "summary": "Write audit log after session revocation completes",
                "criteria_ids": ["audit-trail"],
                "depends_on": ["revoke-access"],
            },
        ],
    })


def run_read_only_research():
    ro_arg = sys.argv[1] if len(sys.argv) > 1 else ""
    refuse_sandbox = ro_arg == "epic-research-refuse-sandbox"
    ro_model = "other"
    ro_level = "low"
    ro_sandbox = "default"
    ro_session = ""
    for line in sys.stdin:
        call = json.loads(line)
        method = call["method"]
        params = call.get("params") or {}
        if method == "initialize":
            assert params["protocolVersion"] == 1
            res = {
                "protocolVersion": 1,
                "agentCapabilities": {},
                "agentInfo": {"name": "codex-acp", "version": "2.13.0"},
            }
        elif method == "session/new":
            assert params["cwd"] == os.getcwd() and params["mcpServers"] == []
            ro_session = "research-" + str(uuid.uuid4())
            res = {"sessionId": ro_session, "configOptions": _ro_options(ro_model, ro_level, ro_sandbox)}
        elif method == "session/set_config_option":
            assert params["sessionId"] == ro_session
            if params["configId"] == "model":
                ro_model = params["value"]
            elif params["configId"] == "reasoning_effort":
                ro_level = params["value"]
            elif params["configId"] == "mode" and not refuse_sandbox:
                ro_sandbox = params["value"]
            res = {"configOptions": _ro_options(ro_model, ro_level, ro_sandbox)}
        elif method == "session/prompt":
            assert params["sessionId"] == ro_session
            if refuse_sandbox:
                Path(os.environ["HOME"], "unexpected-prompt.marker").write_text("prompted\n", encoding="utf-8")
            readme_line = _ro_check_native_research(ro_sandbox)
            prompt_text = "\n".join(
                block.get("text", "") for block in params.get("prompt", []) if isinstance(block, dict)
            )
            proposal = _ro_build_proposal(prompt_text, readme_line)
            _ro_send({
                "method": "session/update",
                "params": {
                    "sessionId": ro_session,
                    "update": {
                        "sessionUpdate": "agent_message_chunk",
                        "content": {"type": "text", "text": proposal},
                    },
                },
            })
            res = {"stopReason": "end_turn"}
        else:
            raise ValueError(method)
        _ro_send({"id": call["id"], "result": res})


if os.environ.get("ARTEL_ACP_MODE") == "read_only":
    run_read_only_research()
    sys.exit(0)


mode = sys.argv[1]
role = os.environ["ARTEL_ACP_PARTICIPANT"]
invocation_log = sys.argv[2] if len(sys.argv) > 2 else ""
scenario_map_path = sys.argv[3] if len(sys.argv) > 3 else ""
EX_TEMPFAIL = 75


def recovery_scenario():
    pinned = Path("fixture-scenario")
    if pinned.exists():
        return pinned.read_text(encoding="utf-8").strip()
    if scenario_map_path and Path(scenario_map_path).exists():
        slug = Path(scenario_map_path).read_text(encoding="utf-8").strip()
        pinned.write_text(slug, encoding="utf-8")
        return slug
    return ""


def log_invocation(event):
    if not invocation_log:
        return
    with open(invocation_log, "a", encoding="utf-8") as handle:
        handle.write(json.dumps({
            "event": event,
            "request_id": os.environ.get("ARTEL_ACP_REQUEST", ""),
            "role": role,
            "cwd": os.getcwd(),
        }) + "\n")


log_invocation("spawn")
model = "gpt-6.2-astra" if role == "coordinator" else "gemini-pro-orchestrator-neon"
if mode == "usage-bare-claude":
    model = "claude-sonnet-4-5"
model_option = "engine" if mode == "category" else "model"
model_value = "other"
level_value = "low"
session_id = ""


def send(data):
    print(json.dumps({"jsonrpc": "2.0", **data}), flush=True)


def options():
    result = [{"id": model_option, "type": "select", "currentValue": model_value,
               "options": [{"group": "models", "name": "Models",
                            "options": [{"value": model, "name": model}, {"value": "other", "name": "Other"}]}]}]
    if role == "coordinator" or model_value == "other":
        result.append({"id": "reasoning_effort" if role == "coordinator" else "thought_level",
                       "type": "select", "currentValue": level_value,
                       "options": [{"value": "low"}, {"value": "high"}]})
    if mode == "category":
        result[0]["category"] = "model"
        result.append({"id": "compaction", "type": "boolean", "currentValue": True})
    return result


def cli(command, *args):
    return json.loads(subprocess.check_output(
        [os.environ["ARTEL_ACP_CLI"], "requests", command, "--endpoint",
         os.environ["ARTEL_ACP_ENDPOINT"], *args], text=True, timeout=15))


def cli_expect_fail(command, *args):
    res = subprocess.run(
        [os.environ["ARTEL_ACP_CLI"], "requests", command, "--endpoint",
         os.environ["ARTEL_ACP_ENDPOINT"], *args],
        text=True, capture_output=True, timeout=15, check=False,
    )
    assert res.returncode != 0, f"expected {command} {args} to fail, got 0: {res.stdout}"


def review_pilot(request, cards, messages):
    goal = request["goal"]
    if role == "coordinator":
        if request["state"] == "todo":
            started = cli("start")
            assert started["review_required"] is True, started
            if goal.startswith("Review clean 3-card:"):
                c1 = cli("add-card", "--title", "Card 1")
                c2 = cli("add-card", "--title", "Card 2", "--depends-on", c1["id"])
                cli("add-card", "--title", "Card 3", "--depends-on", c2["id"])
            elif goal.startswith("Review rework major:"):
                ca = cli("add-card", "--title", "Card A")
                cli("add-card", "--title", "Card B", "--depends-on", ca["id"])
            elif goal.startswith("Review degraded retry:"):
                cli("add-card", "--title", "Card D")
            else:
                raise AssertionError(f"unexpected review goal: {goal}")
            return

        for card in cards:
            if card["state"] == "development":
                asked = [m for m in messages if m["author"] == card["id"] and m["recipient"] == "coordinator"]
                replied = [m for m in messages if m["author"] == "coordinator" and m["recipient"] == card["id"]]
                if len(asked) > len(replied):
                    cli("message", "--recipient", card["id"], "--text", f"Proceed on {card['title']}")
                    return

        for card in cards:
            if card["state"] == "review":
                cli("move", "--card", card["id"], "--state", "done",
                    "--expected-version", str(card["version"]), "--reason", f"Verified {card['title']}")
                return

        assert all(c["state"] == "done" for c in cards), cards
        reviews = cli("reviews")["items"]
        card_ver_args = []
        for c in cards:
            card_ver_args.extend(["--card-version", f"{c['id']}@{c['version']}"])

        if not reviews:
            if goal.startswith("Review clean 3-card:"):
                for name in ("card1.txt", "card2.txt", "card3.txt"):
                    assert Path(name).read_text(encoding="utf-8").strip() == name
                Path("integration.txt").write_text("integrated 3 cards\n", encoding="utf-8")
                subprocess.run(["git", "add", "integration.txt"], check=True)
                subprocess.run(["git", "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid",
                                "commit", "-qm", "integrate 3 cards", "--", "integration.txt"], check=True)
            tip = subprocess.check_output(["git", "rev-parse", "HEAD"], text=True).strip()
            cli_expect_fail("close", "--revision", tip, "--verification", "cannot close before revmux",
                            "--summary", "Attempted close before revmux", *card_ver_args)
            cli("request-review", "--revision", tip, "--verification", f"scenario verified at {tip}", *card_ver_args)
            return

        latest = cli("review", "--review", reviews[-1]["id"])
        tip = subprocess.check_output(["git", "rev-parse", "HEAD"], text=True).strip()
        if latest["state"] == "passed":
            assert latest["head_revision"] == tip
            cli("close", "--revision", tip, "--verification", f"verified after revmux at {tip}",
                "--summary", f"Completed {goal} after revmux pass", *card_ver_args)
            return
        if latest["state"] == "failed":
            assert latest["findings"] and latest["findings"][0]["severity"] == "major"
            assert latest["findings"][0]["file"] == "a.txt"
            if latest["head_revision"] != tip:
                assert Path("a.txt").read_text(encoding="utf-8") == "v2-fixed\n"
                cli("request-review", "--revision", tip, "--verification", f"re-verified scenario at {tip}", *card_ver_args)
                return
            cli_expect_fail("close", "--revision", tip, "--verification", "cannot close on failed revmux",
                            "--summary", "Attempted close on failed revmux", *card_ver_args)
            card_a = next(c for c in cards if c["title"] == "Card A")
            assert card_a["state"] == "done"
            cli("move", "--card", card_a["id"], "--state", "development",
                "--expected-version", str(card_a["version"]), "--reason", "Fix major finding in a.txt")
            cli("message", "--recipient", card_a["id"], "--text", "Fix major: a.txt")
            return
        if latest["state"] == "degraded":
            assert latest["sources"]["degraded"] == ["peer"]
            cli_expect_fail("close", "--revision", tip, "--verification", "cannot close on degraded revmux",
                            "--summary", "Attempted close on degraded revmux", *card_ver_args)
            cli_expect_fail("request-review", "--revision", tip, "--verification", "blind retry blocked", *card_ver_args)
            cli("request-review", "--revision", tip, "--verification", f"explicit retry after degraded at {tip}",
                "--retry-of", latest["id"], *card_ver_args)
            return
        raise AssertionError(f"unexpected review state: {latest}")

    card = cards[0]

    def move(state, *args):
        return cli("move", "--card", role, "--state", state, "--expected-version", str(card["version"]), *args)

    if card["state"] == "planned":
        move("development")
        cli("message", "--recipient", "coordinator", "--text", f"Spec for {card['title']}?")
        return

    assert card["state"] == "development"
    dev_msgs = [m for m in messages if m["author"] == "coordinator" and m["recipient"] == role]
    assert dev_msgs, messages
    reply = dev_msgs[-1]
    if goal.startswith("Review clean 3-card:"):
        idx = card["title"].split()[-1]
        filename = f"card{idx}.txt"
        Path(filename).write_text(f"{filename}\n", encoding="utf-8")
    elif goal.startswith("Review rework major:"):
        if card["title"] == "Card A":
            filename = "a.txt"
            if reply["text"] == "Fix major: a.txt":
                assert card["revision"] == ""
                Path(filename).write_text("v2-fixed\n", encoding="utf-8")
            else:
                Path(filename).write_text("v1-buggy\n", encoding="utf-8")
        else:
            filename = "b.txt"
            Path(filename).write_text("ok\n", encoding="utf-8")
    elif goal.startswith("Review degraded retry:"):
        filename = "deg.txt"
        Path(filename).write_text("degraded test\n", encoding="utf-8")
    else:
        raise AssertionError(f"unexpected review goal: {goal}")

    subprocess.run(["git", "add", filename], check=True)
    subprocess.run(["git", "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid",
                    "commit", "-qm", f"commit {filename}", "--", filename], check=True)
    rev = subprocess.check_output(["git", "rev-parse", "HEAD"], text=True).strip()
    move("review", "--revision", rev)


def worktree_pilot(request, cards, messages):
    goal = request["goal"]
    decisions = cli("decisions")["items"]

    if role == "coordinator":
        if request["state"] == "todo":
            cli("start")
            cli("add-card", "--title", f"Implement {goal}")
            return
        card = cards[0]
        if goal.startswith("Worktree A:"):
            if card["state"] == "development":
                assert messages[-1]["recipient"] == role
                if not decisions:
                    cli("ask", "--question", "Which suffix for request A?", "--scope", f"{goal} README.txt",
                        "--option", "alpha", "--option", "beta", "--recommendation", "alpha")
                    return
                choice = decisions[0]["choice"]
                assert choice
                cli("message", "--recipient", card["id"], "--text", choice)
                return
            if card["state"] == "review":
                choice = decisions[0]["choice"]
                rev = card["revision"]
                content = subprocess.check_output(["git", "show", f"{rev}:README.txt"], text=True)
                assert content == f"base\nrequest-a-draft\nrequest-a-choice:{choice}\n"
                cli("move", "--card", card["id"], "--state", "done",
                    "--expected-version", str(card["version"]), "--reason", "checked README.txt revision")
                cli("close", "--revision", rev, "--verification", f"verified README.txt at {rev}",
                    "--summary", f"Updated README.txt with choice {choice}")
                return
            raise AssertionError(f"unexpected card state for Worktree A coordinator: {card}")

        if goal.startswith("Worktree C:"):
            if card["state"] == "development" and not decisions:
                assert messages[-1]["recipient"] == role
                cli("ask", "--question", "Which suffix for request C?", "--scope", f"{goal} README.txt",
                    "--option", "alpha", "--option", "beta", "--recommendation", "alpha")
                return
            raise AssertionError(f"Worktree C should stay blocked after workspace loss (role={role})")

        if goal.startswith(("Worktree B:", "Worktree D:")):
            value = "bravo" if goal.startswith("Worktree B:") else "delta"
            prefix = "request-b" if goal.startswith("Worktree B:") else "request-d"
            if card["state"] == "review":
                rev = card["revision"]
                content = subprocess.check_output(["git", "show", f"{rev}:README.txt"], text=True)
                assert content == f"base\n{prefix}:{value}\n"
                cli("move", "--card", card["id"], "--state", "done",
                    "--expected-version", str(card["version"]), "--reason", "checked README.txt revision")
                cli("close", "--revision", rev, "--verification", f"verified {prefix} at {rev}",
                    "--summary", f"Updated README.txt for {prefix}")
                return
            assert messages[-1]["recipient"] == role and messages[-1]["text"] == "What value?"
            cli("message", "--recipient", messages[-1]["author"], "--text", value)
            return

        raise AssertionError(f"unexpected worktree acceptance goal: {goal}")

    card = cards[0]

    def move(state, *args):
        return cli("move", "--card", role, "--state", state, "--expected-version", str(card["version"]), *args)

    if goal.startswith("Worktree C:"):
        if card["state"] == "planned":
            move("development")
            assert Path("README.txt").read_text(encoding="utf-8") == "base\n"
            assert not Path("owner-untracked.txt").exists()
            Path("README.txt").write_text("base\nrequest-c-draft\n", encoding="utf-8")
            cli("message", "--recipient", "coordinator", "--text", "Drafted README.txt before workspace loss check")
            return
        raise AssertionError(f"Worktree C should stay blocked after workspace loss (role={role})")

    if card["state"] == "planned":
        move("development")
        assert Path("README.txt").read_text(encoding="utf-8") == "base\n"
        assert not Path("owner-untracked.txt").exists()
        if goal.startswith("Worktree A:"):
            Path("README.txt").write_text("base\nrequest-a-draft\n", encoding="utf-8")
            cli("message", "--recipient", "coordinator", "--text", "Drafted README.txt; need owner suffix choice")
        elif goal.startswith(("Worktree B:", "Worktree D:")):
            cli("message", "--recipient", "coordinator", "--text", "What value?")
        else:
            raise AssertionError(f"unexpected worktree acceptance goal: {goal}")
        return

    reply = messages[-1]
    assert reply["recipient"] == role and reply["author"] == "coordinator"
    assert card["state"] == "development"
    assert not Path("owner-untracked.txt").exists()
    if goal.startswith("Worktree A:"):
        existing = Path("README.txt").read_text(encoding="utf-8")
        assert existing == "base\nrequest-a-draft\n"
        Path("README.txt").write_text(existing + f"request-a-choice:{reply['text']}\n", encoding="utf-8")
        commit_msg = "record Worktree A"
    elif goal.startswith(("Worktree B:", "Worktree D:")):
        assert Path("README.txt").read_text(encoding="utf-8") == "base\n"
        prefix = "request-b" if goal.startswith("Worktree B:") else "request-d"
        Path("README.txt").write_text(f"base\n{prefix}:{reply['text']}\n", encoding="utf-8")
        commit_msg = f"record {prefix}"
    else:
        raise AssertionError(f"unexpected worktree acceptance goal: {goal}")
    subprocess.run(["git", "add", "README.txt"], check=True)
    subprocess.run(["git", "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid",
                    "commit", "-qm", commit_msg, "--", "README.txt"], check=True)
    rev = subprocess.check_output(["git", "rev-parse", "HEAD"], text=True).strip()
    move("review", "--revision", rev)


def notify_pilot():
    request = cli("show")
    cards = cli("cards")["items"]
    messages = cli("channel")["items"]
    decisions = cli("decisions")["items"]
    goal = request["goal"]

    if role == "coordinator":
        if request["state"] == "todo":
            cli("start")
            if goal == "Notify happy path":
                cli("ask", "--question", "Choose output format?", "--scope", "greeting-format",
                    "--option", "compact", "--option", "verbose", "--recommendation", "compact")
                return
            if goal == "Notify block and recovery":
                cli("ask", "--question", "Pick retry strategy?", "--scope", "retry-policy",
                    "--option", "bounded", "--option", "manual", "--recommendation", "bounded")
                return
            if goal == "Notify answered before delivery":
                cli("ask", "--question", "Use local cache?", "--scope", "cache-policy",
                    "--option", "yes", "--option", "no", "--recommendation", "yes")
                return
            if goal == "Notify late bind open":
                cli("ask", "--question", "Select target mode?", "--scope", "target-mode",
                    "--option", "fast", "--option", "safe", "--recommendation", "safe")
                return
            if goal == "Notify quick complete":
                cli("add-card", "--title", "Quick change")
                return
            if goal == "Notify multicard summary":
                c1 = cli("add-card", "--title", "Card 1: core")
                cli("add-card", "--title", "Card 2: cli", "--depends-on", c1["id"])
                return
            raise AssertionError(f"unexpected notify goal: {goal}")

        if not cards:
            if goal == "Notify happy path":
                assert len(decisions) == 1 and decisions[0]["choice"] == "compact", decisions
                cli("add-card", "--title", "Implement greeting")
                return
            if goal == "Notify block and recovery":
                assert len(decisions) == 1 and decisions[0]["choice"] == "bounded", decisions
                if not any(m["author"] == "owner" and m["recipient"] == "coordinator" for m in messages):
                    return
                cli("add-card", "--title", "Implement bounded retry")
                return
            if goal == "Notify answered before delivery":
                assert len(decisions) == 1 and decisions[0]["choice"] == "yes", decisions
                cli("add-card", "--title", "Implement cache flag")
                return
            if goal == "Notify late bind open":
                assert len(decisions) == 1 and decisions[0]["choice"] == "safe", decisions
                cli("add-card", "--title", "Implement safe mode")
                return
            raise AssertionError(f"unexpected notify goal with no cards: {goal}")

        if goal == "Notify multicard summary":
            for c in cards:
                if c["state"] == "review":
                    cli("move", "--card", c["id"], "--state", "done",
                        "--expected-version", str(c["version"]), "--reason", f"Verified {c['title']}")
            cards = cli("cards")["items"]
            if all(c["state"] == "done" for c in cards):
                card_ver_args = []
                for c in cards:
                    card_ver_args.extend(["--card-version", f"{c['id']}@{c['version']}"])
                tip = subprocess.check_output(["git", "rev-parse", "HEAD"], text=True).strip()
                summary = (
                    "Итог по двум карточкам:\n"
                    "- Выполнены core и cli.\n"
                    "- Проверено локально.\n"
                    "Ограничения: только локальная ветка."
                )
                cli("close", "--revision", tip,
                    "--verification", "SECRET-MULTICARD-VERIFICATION-PROSE",
                    "--summary", summary, *card_ver_args)
            return

        card = cards[0]
        assert card["state"] == "review", card
        if goal == "Notify happy path":
            reason, verification, summary = "Verified greeting", "SECRET-VERIFICATION-PROSE-DO-NOT-LEAK", "SECRET-SUMMARY-PROSE-DO-NOT-LEAK"
        elif goal == "Notify block and recovery":
            reason, verification, summary = "Verified retry", "verified after unblock", "Implemented bounded retry after unblock"
        elif goal == "Notify answered before delivery":
            reason, verification, summary = "Verified cache", "verified cache", "Implemented cache flag"
        elif goal == "Notify late bind open":
            reason, verification, summary = "Verified safe mode", "verified safe mode", "Implemented safe mode"
        elif goal == "Notify quick complete":
            reason, verification, summary = "Verified quick", "verified quick", "Completed quick notification request"
        else:
            raise AssertionError(f"unexpected notify review goal: {goal}")
        cli("move", "--card", card["id"], "--state", "done",
            "--expected-version", str(card["version"]), "--reason", reason)
        cli("close", "--revision", card["revision"], "--verification", verification, "--summary", summary)
        return

    card = cards[0]
    assert card["state"] == "planned", card
    moved = cli("move", "--card", role, "--state", "development", "--expected-version", str(card["version"]))
    filename = f"card-{card['id']}.txt"
    Path(filename).write_text(f"{goal}\n", encoding="utf-8")
    subprocess.run(["git", "add", filename], check=True)
    subprocess.run(["git", "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid",
                    "commit", "-qm", f"implement {filename}", "--", filename], check=True)
    rev = subprocess.check_output(["git", "rev-parse", "HEAD"], text=True).strip()
    cli("move", "--card", role, "--state", "review",
        "--expected-version", str(moved["version"]), "--revision", rev)


def autonomy_pilot(request, cards, messages):
    goal = request["goal"]
    decisions = cli("decisions")["items"]

    if role == "coordinator":
        if goal.startswith("Autonomy direct CLI:"):
            if request["state"] == "todo":
                cli("start")
                card = cli("add-card", "--title", "Apply agreed CLI contract")
                cli("message", "--recipient", card["id"], "--text",
                    "Applied agreed CLI contract from goal (projects readiness exit 3 when ready=false and 0 when ready=true; mandatory close summary); no owner decision required.")
                return
            card, = cards
            assert card["state"] == "review" and decisions == [], (card, decisions)
            rev = card["revision"]
            content = subprocess.check_output(["git", "show", f"{rev}:autonomy-direct.txt"], text=True)
            assert content == "readiness_exit_unready=3\nreadiness_exit_ready=0\nclose_summary=required\n", repr(content)
            cli("move", "--card", card["id"], "--state", "done",
                "--expected-version", str(card["version"]), "--reason", "Verified single-card agreed CLI change")
            cli("close", "--revision", rev, "--verification", f"verified agreed CLI contract at {rev}",
                "--summary", "Applied agreed CLI behavior in one card without unnecessary clarification or owner pause.")
            return

        if goal.startswith("Autonomy choice and reuse:"):
            if request["state"] == "todo":
                cli("start")
                cli("ask",
                    "--question", "Which public CLI output verbosity should this feature use?",
                    "--scope", "Public output mode for core and CLI cards in this request",
                    "--option", "compact", "--option", "detailed", "--recommendation", "compact")
                return
            assert len(decisions) == 1 and decisions[0]["choice"] == "detailed" and decisions[0]["answered_by"] == "owner", decisions
            dec = decisions[0]
            if not cards:
                c1 = cli("add-card", "--title", "Autonomy Card 1: core output")
                cli("add-card", "--title", "Autonomy Card 2: cli output", "--depends-on", c1["id"])
                cli("message", "--recipient", c1["id"], "--text",
                    f"Applied owner decision {dec['id']} (choice={dec['choice']}, scope={dec['scope']}) for {c1['title']}.")
                return
            c1, c2 = cards
            if c1["state"] == "review":
                assert c2["state"] == "planned", c2
                rev1 = c1["revision"]
                assert subprocess.check_output(["git", "show", f"{rev1}:autonomy-core.txt"], text=True) == f"mode={dec['choice']}\n"
                cli("move", "--card", c1["id"], "--state", "done",
                    "--expected-version", str(c1["version"]), "--reason", "Verified Card 1 with owner choice")
                cli("message", "--recipient", c2["id"], "--text",
                    f"Reused owner decision {dec['id']} (choice={dec['choice']}, scope={dec['scope']}) for {c2['title']} without asking again.")
                return
            assert c1["state"] == "done" and c2["state"] == "review", cards
            rev2 = c2["revision"]
            assert subprocess.check_output(["git", "show", f"{rev2}:autonomy-core.txt"], text=True) == f"mode={dec['choice']}\n"
            assert subprocess.check_output(["git", "show", f"{rev2}:autonomy-cli.txt"], text=True) == f"cli_mode={dec['choice']}\n"
            done_c2 = cli("move", "--card", c2["id"], "--state", "done",
                          "--expected-version", str(c2["version"]), "--reason", "Verified Card 2 reusing owner choice")
            cli("close", "--revision", rev2,
                "--verification", f"verified core and CLI output using owner choice {dec['choice']} at {rev2}",
                "--summary", f"Implemented core and CLI output in {dec['choice']} mode reusing the confirmed owner decision across both cards.",
                "--card-version", f"{c1['id']}@{c1['version']}",
                "--card-version", f"{done_c2['id']}@{done_c2['version']}")
            return

        raise AssertionError(f"unexpected autonomy goal: {goal}")

    card, = cards
    assert card["state"] == "planned", card
    moved = cli("move", "--card", role, "--state", "development", "--expected-version", str(card["version"]))
    if goal.startswith("Autonomy direct CLI:"):
        assert decisions == [], decisions
        assert any(m["author"] == "coordinator" and m["recipient"] == role for m in messages), messages
        filename = "autonomy-direct.txt"
        Path(filename).write_text("readiness_exit_unready=3\nreadiness_exit_ready=0\nclose_summary=required\n", encoding="utf-8")
    elif goal.startswith("Autonomy choice and reuse:"):
        assert len(decisions) == 1 and decisions[0]["choice"] == "detailed", decisions
        choice = decisions[0]["choice"]
        if card["title"].startswith("Autonomy Card 1:"):
            filename = "autonomy-core.txt"
            Path(filename).write_text(f"mode={choice}\n", encoding="utf-8")
        elif card["title"].startswith("Autonomy Card 2:"):
            assert Path("autonomy-core.txt").read_text(encoding="utf-8") == f"mode={choice}\n"
            filename = "autonomy-cli.txt"
            Path(filename).write_text(f"cli_mode={choice}\n", encoding="utf-8")
        else:
            raise AssertionError(f"unexpected autonomy card: {card}")
    else:
        raise AssertionError(f"unexpected autonomy goal: {goal}")
    subprocess.run(["git", "add", filename], check=True)
    subprocess.run(["git", "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid",
                    "commit", "-qm", f"implement {filename}", "--", filename], check=True)
    rev = subprocess.check_output(["git", "rev-parse", "HEAD"], text=True).strip()
    cli("move", "--card", role, "--state", "review",
        "--expected-version", str(moved["version"]), "--revision", rev)


def planning_consultation_pilot(request, cards, messages):
    goal = request["goal"]
    decisions = cli("decisions")["items"]

    if role == "coordinator":
        if request["state"] == "todo":
            cli("start")
            card = cli("add-card", "--title", "Initial plan: direct in-place persistence", "--consultation")
            assert card["state"] == "planned" and card["consultation"] == "pending" and card["version"] == 1, card
            cli("message", "--recipient", card["id"], "--text",
                "Goal: safe local config persistence. Constraints: preserve README.txt base. "
                "Assumption: direct in-place write is sufficient. "
                "Question: inspect repository and report risks, stages, dependencies or verification checks before implementation.")
            # Core must reject premature same-turn approval before the developer replies in a separate turn.
            cli_expect_fail(
                "approve-card", "--card", card["id"], "--expected-version", "1",
                "--reason", "premature same-turn approval without developer reply",
            )
            return

        card, = cards
        if card["state"] == "planned" and card.get("consultation") == "pending":
            assert any(
                m["author"] == card["id"] and m["recipient"] == "coordinator" and "atomic temp-file rename" in m["text"]
                for m in messages
            ), messages
            approved = cli(
                "approve-card",
                "--card", card["id"],
                "--expected-version", str(card["version"]),
                "--title", "Revised plan: atomic temp-file rename persistence with fsync check",
                "--reason", "Adopted developer risk finding from README.txt inspection: switched from in-place write to atomic temp-file rename with fsync check",
            )
            assert approved["state"] == "planned" and approved["consultation"] == "resolved" and approved["version"] == 2, approved
            return

        assert card["state"] == "review" and card.get("consultation") == "resolved" and decisions == [], (card, decisions)
        rev = card["revision"]
        content = subprocess.check_output(["git", "show", f"{rev}:planning-consult.txt"], text=True)
        assert content == "strategy=atomic_temp_rename\ncheck=fsync_verified\n", repr(content)
        cli("move", "--card", card["id"], "--state", "done",
            "--expected-version", str(card["version"]),
            "--reason", "Verified revised atomic temp-file rename persistence")
        cli("close", "--revision", rev,
            "--verification", f"verified revised atomic persistence at {rev}",
            "--summary", "Consulted developer before implementation, revised card to atomic temp-file rename with fsync check, and verified the committed change.")
        return

    card = cli("card", "--card", role)
    if card.get("consultation") == "pending":
        assert card["state"] == "planned" and card["version"] == 1, card
        assert Path("README.txt").read_text(encoding="utf-8") == "base\n"
        assert any(m["author"] == "coordinator" and m["recipient"] == role for m in messages), messages
        # Core must block premature development start and developer self-approval during consultation.
        cli_expect_fail("move", "--card", role, "--state", "development", "--expected-version", str(card["version"]))
        cli_expect_fail("approve-card", "--card", role, "--expected-version", str(card["version"]), "--reason", "self approve")
        assert subprocess.check_output(["git", "rev-parse", "HEAD"], text=True).strip() == request["workspace"]["base_revision"]
        cli("message", "--recipient", "coordinator", "--text",
            "Inspected README.txt in repo: direct in-place write risks partial corruption on interruption. "
            "Proposal: switch card plan to atomic temp-file rename with fsync verification check; single card is sufficient.")
        return

    assert card["state"] == "planned" and card.get("consultation") == "resolved" and card["version"] == 2, card
    assert "atomic temp-file rename" in card["title"], card
    transitions = cli("transitions", "--card", role)["items"]
    assert len(transitions) == 1 and transitions[0]["from"] == "planned" and transitions[0]["to"] == "planned", transitions
    assert transitions[0]["author"] == "coordinator" and "atomic temp-file rename" in transitions[0]["reason"], transitions
    moved = cli("move", "--card", role, "--state", "development", "--expected-version", str(card["version"]))
    filename = "planning-consult.txt"
    Path(filename).write_text("strategy=atomic_temp_rename\ncheck=fsync_verified\n", encoding="utf-8")
    subprocess.run(["git", "add", filename], check=True)
    subprocess.run(["git", "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid",
                    "commit", "-qm", f"implement {filename}", "--", filename], check=True)
    rev = subprocess.check_output(["git", "rev-parse", "HEAD"], text=True).strip()
    cli("move", "--card", role, "--state", "review",
        "--expected-version", str(moved["version"]), "--revision", rev)


def pilot():
    request = cli("show")
    Path("fixture-goal").write_text(request["goal"], encoding="utf-8")
    cards = cli("cards")["items"]
    messages = cli("channel")["items"]
    acceptance = mode == "acceptance"
    if acceptance and request["goal"].startswith("Autonomy "):
        autonomy_pilot(request, cards, messages)
        return
    if acceptance and request["goal"].startswith("Planning consult:"):
        planning_consultation_pilot(request, cards, messages)
        return
    if acceptance and request["goal"].startswith("Worktree "):
        worktree_pilot(request, cards, messages)
        return
    if (acceptance or mode == "stats-e2e") and request["goal"].startswith("Review "):
        review_pilot(request, cards, messages)
        return
    stats_e2e = mode == "stats-e2e"
    per_request = acceptance or stats_e2e
    review_return = acceptance or (stats_e2e and request["goal"] == "Completed with partial usage")
    filename = f'{request["id"]}.txt' if per_request else "fixture-result.txt"
    needs_choice = (acceptance and request["goal"].startswith("Choose ")) or (
        stats_e2e and request["goal"] == "Live work with missing usage and owner decision"
    )
    decisions = cli("decisions")["items"] if needs_choice else []
    value = decisions[0]["choice"] if decisions else "orchard"

    if role == "coordinator":
        if request["state"] == "todo":
            cli("start")
            if needs_choice:
                cli("ask", "--question", "Which public label?", "--scope", "This request's output",
                    "--option", "orchard", "--option", "grove", "--recommendation", "orchard")
                return
        if not cards:
            assert value
            cli("add-card", "--title", "Implement local fixture")
        elif cards[0]["state"] == "review":
            card = cards[0]
            if Path("result-handed-off").exists() and request["goal"] == "Recover the submitted label":
                # Recovery must fence even descendants which detached from the adapter.
                for pid in Path("fixture-child-pids").read_text().split():
                    assert not Path("/proc", pid).exists()
            rev = card["revision"]
            content = subprocess.check_output(["git", "show", f"{rev}:{filename}"], text=True)
            if review_return and content == value:
                cli("move", "--card", card["id"], "--state", "development",
                    "--expected-version", str(card["version"]), "--reason", "Review: add a final newline.")
                cli("message", "--recipient", card["id"], "--text", "Review: add a final newline.")
                return
            assert content == value + ("\n" if review_return else "")
            cli("move", "--card", card["id"], "--state", "done",
                "--expected-version", str(card["version"]), "--reason", "checked submitted Git blob")
            proof = f"verified {value} plus newline at {rev}:{filename}" if review_return else "read orchard from fixture-result.txt"
            cli("close", "--revision", rev, "--verification", proof, "--summary", f"Completed {request['goal']}")
        else:
            assert messages[-1]["recipient"] == role and messages[-1]["text"] == "What value?"
            cli("message", "--recipient", messages[-1]["author"], "--text", value)
        return

    card = cards[0]
    def move(state, *args):
        return cli("move", "--card", role, "--state", state, "--expected-version", str(card["version"]), *args)

    if card["state"] == "planned":
        move("development")
        if stats_e2e and request["goal"] == "Live running work":
            Path("stats-live-running").touch()
            while not Path("stats-release-running").exists():
                time.sleep(0.05)
        cli("message", "--recipient", "coordinator", "--text", "What value?")
        return

    reply = messages[-1]
    assert reply["recipient"] == role and reply["author"] == "coordinator"
    assert card["state"] == "development"
    correction = reply["text"] == "Review: add a final newline."
    if correction:
        assert card["revision"] == ""
        with open(filename, "a", encoding="utf-8") as result:
            result.write("\n")
    else:
        with open(filename, "x", encoding="utf-8") as result:
            result.write(reply["text"])
    subprocess.run(["git", "add", filename], check=True)
    subprocess.run(["git", "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid",
                    "commit", "-qm", "record fixture result", "--", filename], check=True)
    rev = subprocess.check_output(["git", "rev-parse", "HEAD"], text=True).strip()
    move("review", "--revision", rev)
    if mode == "interrupt-result" or correction and request["goal"] == "Recover the submitted label":
        if mode == "acceptance":
            helper = """import os, subprocess, sys, time
from pathlib import Path
child = subprocess.Popen([sys.executable, "-c", "import time; time.sleep(60)"], start_new_session=True)
Path("fixture-child-pids").write_text(f"{os.getpid()} {child.pid}")
time.sleep(60)
"""
            subprocess.Popen([sys.executable, "-c", helper], start_new_session=True)
            while not Path("fixture-child-pids").exists():
                time.sleep(0.01)
        Path("result-handed-off").touch()
        signal.pause()


def stats_goal():
    goal_file = Path("fixture-goal")
    if goal_file.exists():
        return goal_file.read_text(encoding="utf-8")
    return ""


def save_stale_grant(name):
    src = os.environ.get("ARTEL_REQUEST_CREDENTIAL_FILE", "")
    if not src or not Path(src).exists():
        return
    priv = Path("stale-grants")
    priv.mkdir(mode=0o700, exist_ok=True)
    priv.chmod(0o700)
    dst = priv / name
    if dst.exists():
        return
    dst.write_bytes(Path(src).read_bytes())
    dst.chmod(0o600)


def assert_setup_grant_rejected():
    res = subprocess.run(
        [os.environ["ARTEL_ACP_CLI"], "requests", "show", "--endpoint", os.environ["ARTEL_ACP_ENDPOINT"]],
        text=True, capture_output=True, timeout=15, check=False,
    )
    assert res.returncode == 1 and "HTTP 401" in res.stderr, (res.returncode, res.stdout, res.stderr)


def spawn_detached_helper_and_exit(code=EX_TEMPFAIL):
    child = subprocess.Popen(
        [sys.executable, "-c", "import time; time.sleep(30)"],
        start_new_session=True,
        stdin=subprocess.DEVNULL,
        stdout=subprocess.DEVNULL,
        stderr=subprocess.DEVNULL,
    )
    Path("fixture-child-pids").write_text(f"{os.getpid()} {child.pid}", encoding="utf-8")
    sys.exit(code)


def recovery_pilot():
    request = cli("show")
    cards = cli("cards")["items"]
    goal = request["goal"]
    if goal.startswith("Recovery post-prompt timeout:"):
        Path("prompt-started").touch()
        signal.pause()
        return
    if role == "coordinator":
        if request["state"] == "todo":
            cli("start")
            cli("add-card", "--title", f"Implement {goal}")
            if goal.startswith("Recovery interim card timeout:"):
                signal.pause()
            return
        card, = cards
        assert card["state"] == "review", card
        rev = card["revision"]
        cli("move", "--card", card["id"], "--state", "done",
            "--expected-version", str(card["version"]), "--reason", "Verified recovered revision")
        cli("close", "--revision", rev, "--verification", f"verified recovery at {rev}",
            "--summary", f"Completed {goal} after automatic setup recovery")
        return
    card, = cards
    assert card["state"] == "planned", card
    moved = cli("move", "--card", role, "--state", "development", "--expected-version", str(card["version"]))
    if goal.startswith("Recovery dev post-prompt timeout:"):
        Path("README.txt").write_text("base\ndeveloper-timeout-edit\n", encoding="utf-8")
        signal.pause()
        return
    filename = f"recovery-{card['id']}.txt"
    Path(filename).write_text(f"{goal}\n", encoding="utf-8")
    subprocess.run(["git", "add", filename], check=True)
    subprocess.run(["git", "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid",
                    "commit", "-qm", f"implement {filename}", "--", filename], check=True)
    rev = subprocess.check_output(["git", "rev-parse", "HEAD"], text=True).strip()
    cli("move", "--card", role, "--state", "review",
        "--expected-version", str(moved["version"]), "--revision", rev)
    if goal.startswith("Recovery confirmed handoff timeout:"):
        signal.pause()


def parallel_e2e_pilot():
    sync_dir = Path(scenario_map_path)
    timeline = sync_dir / "timeline.jsonl"
    req_id = os.environ["ARTEL_ACP_REQUEST"]
    request = cli("show")
    goal = request["goal"]
    cards = cli("cards")["items"]
    decisions = cli("decisions")["items"]
    tag = goal.split(":", 1)[0]

    turn_id = str(uuid.uuid4())

    def record(event):
        with open(timeline, "a", encoding="utf-8") as handle:
            handle.write(json.dumps({
                "event": event,
                "turn_id": turn_id,
                "request_id": req_id,
                "role": role,
                "tag": tag,
                "ts": time.time(),
            }) + "\n")

    def wait_gate(name):
        gate = sync_dir / name
        deadline = time.monotonic() + 20
        while not gate.exists() and time.monotonic() < deadline:
            time.sleep(0.02)
        assert gate.exists(), f"timed out waiting for gate {name}"

    record("turn_start")
    try:
        if goal.startswith("ParallelSeq "):
            seq_id = tag.split()[-1]
            if role == "coordinator":
                if request["state"] == "todo":
                    cli("start")
                    time.sleep(0.05)
                    cli("add-card", "--title", f"Seq card {seq_id}")
                    return
                card, = cards
                if card["state"] == "review":
                    done = cli("move", "--card", card["id"], "--state", "done",
                               "--expected-version", str(card["version"]), "--reason", f"Verified seq {seq_id}")
                    time.sleep(0.05)
                    cli("request-review", "--revision", card["revision"],
                        "--verification", f"verified seq {seq_id}",
                        "--card-version", f"{card['id']}@{done['version']}")
                    return
                reviews = cli("reviews")["items"]
                assert reviews and reviews[-1]["state"] == "passed", reviews
                cli("close", "--revision", card["revision"],
                    "--verification", f"verified seq {seq_id} after revmux",
                    "--summary", f"Completed sequential revmux request {seq_id}",
                    "--card-version", f"{card['id']}@{card['version']}")
                return
            card, = cards
            mv = cli("move", "--card", role, "--state", "development", "--expected-version", str(card["version"]))
            time.sleep(0.06)
            filename = f"seq-{seq_id}.txt"
            Path(filename).write_text(f"seq-{seq_id}\n", encoding="utf-8")
            subprocess.run(["git", "add", filename], check=True)
            subprocess.run(["git", "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid",
                            "commit", "-qm", f"commit {filename}", "--", filename], check=True)
            rev = subprocess.check_output(["git", "rev-parse", "HEAD"], text=True).strip()
            cli("move", "--card", role, "--state", "review", "--expected-version", str(mv["version"]), "--revision", rev)
            return

        if role == "coordinator":
            if request["state"] == "todo":
                cli("start")
                (sync_dir / f"entered-{tag}").write_text(req_id, encoding="utf-8")
                wait_gate(f"release-{tag}-coord")
                if tag == "Parallel A":
                    cli("ask", "--question", "Which execution profile for Parallel A?",
                        "--scope", "Parallel A output",
                        "--option", "fast", "--option", "safe", "--recommendation", "safe")
                else:
                    card = cli("add-card", "--title", f"Implement {tag}")
                    cli("message", "--recipient", card["id"], "--text", f"Channel note for {tag} ({req_id})")
                return
            if not cards:
                assert tag == "Parallel A" and len(decisions) == 1 and decisions[0]["choice"] == "safe", (tag, decisions)
                card = cli("add-card", "--title", "Implement Parallel A")
                cli("message", "--recipient", card["id"], "--text", f"Channel note for {tag} ({req_id})")
                return
            card, = cards
            assert card["state"] == "review", card
            rev = card["revision"]
            done = cli("move", "--card", card["id"], "--state", "done",
                       "--expected-version", str(card["version"]), "--reason", f"Verified {tag}")
            cli("close", "--revision", rev, "--verification", f"verified {tag} at {rev}",
                "--summary", f"Completed {tag} in parallel project",
                "--card-version", f"{card['id']}@{done['version']}")
            return

        card, = cards
        assert card["state"] == "planned", card
        mv = cli("move", "--card", role, "--state", "development", "--expected-version", str(card["version"]))
        if tag == "Parallel A":
            assert len(decisions) == 1 and decisions[0]["choice"] == "safe", decisions
            payload = "base\nparallel-a:safe\n"
        elif tag == "Parallel B":
            payload = "base\nparallel-b\n"
        elif tag == "Parallel C":
            payload = "base\nparallel-c\n"
        else:
            raise AssertionError(f"unexpected parallel tag: {tag}")
        Path("parallel-shared.txt").write_text(payload, encoding="utf-8")
        subprocess.run(["git", "add", "parallel-shared.txt"], check=True)
        subprocess.run(["git", "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid",
                        "commit", "-qm", f"implement {tag}", "--", "parallel-shared.txt"], check=True)
        rev = subprocess.check_output(["git", "rev-parse", "HEAD"], text=True).strip()
        cli("move", "--card", role, "--state", "review", "--expected-version", str(mv["version"]), "--revision", rev)
        if tag in ("Parallel B", "Parallel C"):
            (sync_dir / f"handed-off-{tag}").write_text(rev, encoding="utf-8")
            # Pause after durable submission so the acceptance harness can restart arteld mid-turn
            # and verify zero duplicate developer turns or commits after recovery.
            signal.pause()
    finally:
        record("turn_end")


def epic_research_e2e_pilot():
    req = cli("show")
    cards = cli("cards")["items"]
    goal = req["goal"]
    if goal.startswith("HoldSlot:"):
        Path("hold-entered").write_text("holding\n", encoding="utf-8")
        deadline = time.time() + 30
        while time.time() < deadline and not Path("hold-release").exists():
            time.sleep(0.05)
        return

    ew = req.get("epic_work")
    if ew is not None:
        assert ew["version"] == 2, ew
        assert ew["goal_id"], ew
        item = ew["item"]
        item_key = item["key"]
        assert item_key in ("revoke-access", "audit-log"), ew
        if item_key == "revoke-access":
            assert item.get("depends_on") in (None, []), ew
            assert any("Проверь также уже открытую сессию" in c["check"] for c in ew["criteria"]), ew
        else:
            assert item.get("depends_on") == ["revoke-access"], ew
            assert any(c["id"] == "audit-trail" for c in ew["criteria"]), ew
        ver_flags = ("--expected-epic-version", str(ew["version"]))
        if role == "coordinator":
            if req["state"] == "todo":
                cli("start", *ver_flags)
                cli("add-card", *ver_flags, "--title", f"Implement {item_key}")
                return
            card = cards[0]
            assert card["state"] == "review", card
            done_card = cli(
                "move", "--card", card["id"], "--state", "done",
                "--expected-version", str(card["version"]), *ver_flags,
                "--reason", f"Verified {item_key} epic_work v{ew['version']}",
            )
            rev = done_card["revision"]
            cli(
                "close", "--revision", rev, *ver_flags,
                "--verification", f"verified {item_key} at {rev}",
                "--summary", f"Completed {item_key} for epic v{ew['version']}",
                "--card-version", f"{card['id']}@{done_card['version']}",
            )
            return

        card = cards[0]
        assert card["state"] == "planned", card
        dev_card = cli(
            "move", "--card", role, "--state", "development",
            "--expected-version", str(card["version"]), *ver_flags,
        )
        fname = f"{item_key}.txt"
        Path(fname).write_text(f"{ew['goal_id']}:v{ew['version']}:{item_key}\n", encoding="utf-8")
        subprocess.run(["git", "add", fname], check=True)
        subprocess.run(
            ["git", "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid",
             "commit", "-qm", f"implement {item_key}", "--", fname],
            check=True,
        )
        rev = subprocess.check_output(["git", "rev-parse", "HEAD"], text=True).strip()
        cli(
            "move", "--card", role, "--state", "review",
            "--expected-version", str(dev_card["version"]), *ver_flags,
            "--revision", rev,
        )
        return

    # Ordinary independent request without epic_work.
    if role == "coordinator":
        if req["state"] == "todo":
            cli("start")
            cli("add-card", "--title", "Independent task")
            return
        card = cards[0]
        assert card["state"] == "review", card
        done_card = cli(
            "move", "--card", card["id"], "--state", "done",
            "--expected-version", str(card["version"]), "--reason", "Verified independent task",
        )
        rev = done_card["revision"]
        cli(
            "close", "--revision", rev,
            "--verification", f"verified independent at {rev}",
            "--summary", "Completed independent task",
            "--card-version", f"{card['id']}@{done_card['version']}",
        )
        return

    card = cards[0]
    assert card["state"] == "planned", card
    dev_card = cli("move", "--card", role, "--state", "development", "--expected-version", str(card["version"]))
    Path("independent.txt").write_text("independent-ok\n", encoding="utf-8")
    subprocess.run(["git", "add", "independent.txt"], check=True)
    subprocess.run(
        ["git", "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid",
         "commit", "-qm", "independent work", "--", "independent.txt"],
        check=True,
    )
    rev = subprocess.check_output(["git", "rev-parse", "HEAD"], text=True).strip()
    cli("move", "--card", role, "--state", "review", "--expected-version", str(dev_card["version"]), "--revision", rev)


def count_role_turns():
    log = Path("fixture-turns-" + os.environ["ARTEL_ACP_REQUEST"] if mode in ("acceptance", "stats-e2e", "notify-e2e", "recovery-e2e", "parallel-e2e", "epic-research-e2e") else "fixture-turns")
    if not log.exists():
        return 0
    return sum(1 for line in log.read_text().splitlines() if json.loads(line)[0] == role)


def send_update(update):
    send({"method": "session/update", "params": {"sessionId": session_id, "update": update}})


def fixture_activity():
    raw = {"title": "fixture-activity-secret\x1b", "rawInput": {"command": "fixture-private-command"},
           "locations": [{"path": "/fixture/private/path"}],
           "rawOutput": {"text": "fixture-private-output"}}
    begin = {"sessionUpdate": "tool_call", "toolCallId": "fixture-private-id", "kind": "execute",
             "status": "in_progress", **raw}
    send({"method": "session/update", "params": {"sessionId": "foreign", "update": begin}})
    send_update({"sessionUpdate": "tool_call_update", "toolCallId": "load-replay", "kind": "edit", "status": "completed"})
    send_update({**begin, "toolCallId": "unsupported", "kind": "other"})
    send_update({**begin, "toolCallId": "bad-status", "status": "queued"})
    send_update({**begin, "toolCallId": "ambiguous", "Status": "failed"})
    ambiguous = {"jsonrpc": "2.0", "method": "session/update",
                 "params": {"sessionId": session_id, "update": {**begin, "toolCallId": "duplicate-key"}}}
    print(json.dumps(ambiguous).replace('"status": "in_progress"', '"status": "failed", "status": "in_progress"'), flush=True)
    send({**ambiguous, "result": None})
    send({**ambiguous, "Method": "session/update"})
    send_update(begin)
    for _ in range(100):
        send_update(begin)
    send_update({**begin, "kind": "read", "Kind": "read"})
    send_update({**begin, "kind": "read", "status": "queued"})
    change = {"sessionUpdate": "tool_call_update", "toolCallId": begin["toolCallId"]}
    send_update({**change, "status": "pending"})
    send_update({**change, "kind": "read", "status": "completed"})
    send_update({**change, "kind": None, "status": "completed"})
    send_update({**change, "status": "completed"})
    send_update({**change, "status": "failed"})
    first = {"sessionUpdate": "tool_call", "toolCallId": "conflicting", "kind": "read", "status": "in_progress"}
    send_update(first)
    send_update({**first, "kind": "edit"})
    send_update(first)
    send_update({"sessionUpdate": "tool_call_update", "toolCallId": "conflicting", "kind": "read", "status": "completed"})
    send_update({"sessionUpdate": "tool_call_update", "toolCallId": "conflicting", "status": "failed"})
    send_update({"sessionUpdate": "tool_call", "toolCallId": "second", "kind": "read"})
    send_update({"sessionUpdate": "tool_call_update", "toolCallId": "second", "status": "failed"})


for line in sys.stdin:
    call = json.loads(line)
    method, params = call["method"], call["params"]
    if method == "initialize":
        if mode == "setup-tempfail-init":
            spawn_detached_helper_and_exit(EX_TEMPFAIL)
        if mode == "setup-exit1-init":
            sys.exit(1)
        if mode == "setup-exit2-init":
            sys.exit(2)
        if mode == "setup-exit78-init":
            sys.exit(78)
        if mode == "setup-exit0-init":
            sys.exit(0)
        if mode == "setup-malformed":
            print("not-valid-json", flush=True)
            sys.exit(1)
        if mode == "setup-rpc-error":
            send({"id": call["id"], "error": {"code": -32000, "message": "auth required"}})
            continue
        if mode == "setup-retry-once" and role == "coordinator":
            marker = Path("setup-failed-coordinator")
            if not marker.exists():
                assert_setup_grant_rejected()
                save_stale_grant("stale-grant-coordinator.json")
                marker.touch()
                spawn_detached_helper_and_exit(EX_TEMPFAIL)
        if mode == "recovery-e2e":
            scenario = recovery_scenario()
            if scenario == "transient_both" and role == "coordinator":
                marker = Path("setup-failed-coordinator")
                if not marker.exists():
                    assert_setup_grant_rejected()
                    save_stale_grant("stale-grant-coordinator.json")
                    marker.touch()
                    spawn_detached_helper_and_exit(EX_TEMPFAIL)
            elif scenario == "exhaust_restart":
                save_stale_grant("stale-grant-exhaust.json")
                cnt_file = Path("exhaust-attempts")
                cnt = int(cnt_file.read_text(encoding="utf-8")) if cnt_file.exists() else 0
                cnt_file.write_text(str(cnt + 1), encoding="utf-8")
                sys.exit(EX_TEMPFAIL)
            elif scenario == "permanent_exit1":
                sys.exit(1)
            elif scenario == "permanent_exit78":
                sys.exit(78)
        if mode == "hang":
            Path("fixture-adapter-pid").write_text(str(os.getpid()))
        assert params["protocolVersion"] == 1
        assert "ARTEL_OWNER_TOKEN" not in os.environ
        result = {"protocolVersion": 2 if mode == "setup-bad-version" else 1, "agentCapabilities": {"loadSession": True}}
        if mode == "usage-context-only":
            result["agentInfo"] = {"name": "Antigravity ACP Server", "version": "1.5.28"}
        elif mode == "usage-partial":
            result["agentInfo"] = {"name": "codex-acp", "version": "2.13.0"}
        elif mode == "usage-malformed":
            result["agentInfo"] = {"name": "/home/secret/bin/custom-agent", "version": "dev/../../bad"}
        elif mode == "usage-claude":
            result["agentInfo"] = {"name": "@agentclientprotocol/claude-agent-acp", "title": "Claude Agent", "version": "0.21.0"}
        elif mode == "usage-bare-claude":
            result["agentInfo"] = {"name": "claude", "version": "2.1.0"}
        elif mode == "non-end-turn":
            result["agentInfo"] = {"name": "openma-pi-acp", "version": "0.1.9"}
        elif mode in ("pilot-usage", "stats-e2e", "notify-e2e", "setup-retry-once", "recovery-e2e", "parallel-e2e", "epic-research-e2e"):
            if role == "coordinator":
                result["agentInfo"] = {"name": "codex-acp", "version": "2.13.0"}
            else:
                result["agentInfo"] = {"name": "Antigravity ACP Server", "version": "1.5.28"}
    elif method in ("session/new", "session/load"):
        if mode == "setup-tempfail-session":
            sys.exit(EX_TEMPFAIL)
        if mode == "setup-retry-once" and role != "coordinator":
            marker = Path("setup-failed-developer")
            if not marker.exists():
                assert_setup_grant_rejected()
                save_stale_grant("stale-grant-developer.json")
                marker.touch()
                sys.exit(EX_TEMPFAIL)
        assert params["cwd"] == os.getcwd() and params["mcpServers"] == []
        if method == "session/load":
            session_id = params["sessionId"]
            assert session_id.startswith(role + "-")
            if mode == "activity":
                send_update({"sessionUpdate": "tool_call", "toolCallId": "load-replay", "kind": "edit", "status": "pending"})
                send_update({"sessionUpdate": "usage_update", "cost": {"amount": 0.12, "currency": "USD"}})
            elif mode == "usage-partial":
                send_update({"sessionUpdate": "agent_message_chunk", "content": {"type": "text", "text": "private replay"}})
                send_update({"sessionUpdate": "usage_update", "used": 500, "size": 8000, "cost": {"amount": 0.12, "currency": "USD"}})
            elif mode == "usage-claude":
                send_update({"sessionUpdate": "usage_update", "used": 400, "size": 200000, "cost": {"amount": 0.08, "currency": "USD"}})
            elif mode == "pilot-usage" and role == "coordinator":
                prior = count_role_turns()
                if prior == 1:
                    send_update({"sessionUpdate": "usage_update", "cost": {"amount": 0.10, "currency": "USD"}})
                elif prior >= 2:
                    send_update({"sessionUpdate": "usage_update", "cost": {"amount": 0.25, "currency": "USD"}})
            elif mode == "stats-e2e" and role == "coordinator" and stats_goal() == "Completed with partial usage":
                prior = count_role_turns()
                if prior == 1:
                    send_update({"sessionUpdate": "usage_update", "cost": {"amount": 0.10, "currency": "USD"}})
                elif prior == 2:
                    send_update({"sessionUpdate": "usage_update", "cost": {"amount": 0.25, "currency": "USD"}})
                elif prior >= 3:
                    send_update({"sessionUpdate": "usage_update", "cost": {"amount": 0.35, "currency": "USD"}})
            result = {"configOptions": options()}
        else:
            session_id = role + "-" + str(uuid.uuid4())
            result = {"sessionId": session_id, "configOptions": options()}
    elif method == "session/set_config_option":
        if mode == "setup-tempfail-config":
            sys.exit(EX_TEMPFAIL)
        if mode == "recovery-e2e":
            scenario = recovery_scenario()
            if scenario == "transient_both" and role != "coordinator":
                marker = Path("setup-failed-developer")
                if not marker.exists():
                    assert_setup_grant_rejected()
                    save_stale_grant("stale-grant-developer.json")
                    marker.touch()
                    sys.exit(EX_TEMPFAIL)
        assert params["sessionId"] == session_id
        if params["configId"] == model_option:
            assert params["value"] == model
            substitute_model = mode == "substitute" or (
                mode == "recovery-e2e" and recovery_scenario() == "permanent_config"
            )
            if not substitute_model:
                model_value = model
        else:
            assert params["configId"] == "reasoning_effort" and params["value"] == "high"
            level_value = "high"
            if mode == "reset-model":
                model_value = "other"
            if mode == "deadline" and not Path("continue-setup").exists():
                Path("setting-profile").touch()
                while not Path("continue-setup").exists():
                    time.sleep(0.01)
        result = {"configOptions": options()}
    elif method == "session/prompt":
        assert model_value == model and (role != "coordinator" or level_value == "high")
        assert params["sessionId"] == session_id
        log_invocation("prompt")
        prior = count_role_turns()
        log = "fixture-turns-" + os.environ["ARTEL_ACP_REQUEST"] if mode in ("acceptance", "stats-e2e", "notify-e2e", "recovery-e2e", "parallel-e2e", "epic-research-e2e") else "fixture-turns"
        with open(log, "a", encoding="utf-8") as turns:
            turns.write(json.dumps([role, session_id]) + "\n")
        if mode == "hang":
            signal.pause()
        if mode == "setup-tempfail-post-prompt":
            sys.exit(EX_TEMPFAIL)
        if mode == "group-exit":
            # Only terminate this fixture's own group. A detached helper must
            # still be reaped by the supervisor after the adapter exits.
            assert os.getpgrp() == os.getpid()
            child = subprocess.Popen([sys.executable, "-c", "import time; time.sleep(30)"],
                                     start_new_session=True, stdin=subprocess.DEVNULL,
                                     stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
            Path("fixture-child-pids").write_text(f"{os.getpid()} {child.pid}")
            os.killpg(os.getpgrp(), signal.SIGTERM)
        if mode in ("pilot", "interrupt-result", "acceptance", "pilot-usage", "stats-e2e"):
            pilot()
        elif mode == "notify-e2e":
            notify_pilot()
        elif mode in ("setup-retry-once", "recovery-e2e"):
            recovery_pilot()
        elif mode == "parallel-e2e":
            parallel_e2e_pilot()
        elif mode == "epic-research-e2e":
            epic_research_e2e_pilot()
        result = {"stopReason": "end_turn"}
        if mode in ("activity", "activity-silent", "activity-worker", "activity-worker-silent"):
            if mode == "activity":
                fixture_activity()
            elif mode.startswith("activity-worker"):
                Path("fixture-activity-ready").touch()
                while not Path("fixture-activity-emit").exists():
                    time.sleep(0.01)
                if mode == "activity-worker":
                    fixture_activity()
                Path("fixture-activity-emitted").touch()
                sample = 0
                while not Path("fixture-activity-release").exists():
                    if mode == "activity-worker":
                        # The observer may skip a write while SQLite is busy.
                        # Keep providing distinct operations until the test reads one.
                        send_update({"sessionUpdate": "tool_call", "toolCallId": f"snapshot-{sample}",
                                     "kind": "read", "status": "failed"})
                        sample += 1
                    time.sleep(0.05)
            send_update({"sessionUpdate": "usage_update", "cost": {"amount": 0.27, "currency": "USD"}})
            result["usage"] = {"inputTokens": 80, "outputTokens": 20}
        elif mode == "usage-context-only":
            send_update({"sessionUpdate": "usage_update", "used": 1234, "size": 32000})
        elif mode == "usage-partial":
            if prior == 0:
                send_update({"sessionUpdate": "usage_update", "used": 500, "size": 8000, "cost": {"amount": 0.12, "currency": "USD"}})
                result["usage"] = {"inputTokens": 100, "outputTokens": 0}
            else:
                send_update({"sessionUpdate": "usage_update", "used": 900, "size": 8000, "cost": {"amount": 0.27, "currency": "USD"}})
                result["usage"] = {"inputTokens": 80, "outputTokens": 20, "thoughtTokens": 5, "modelCalls": 2}
        elif mode == "usage-claude":
            if prior == 0:
                send_update({"sessionUpdate": "usage_update", "used": 400, "size": 200000, "cost": {"amount": 0.08, "currency": "USD"}})
                result["usage"] = {"inputTokens": 120, "outputTokens": 45, "cachedReadTokens": 300, "cachedWriteTokens": 50}
            else:
                send_update({"sessionUpdate": "usage_update", "used": 900, "size": 200000})
        elif mode == "usage-malformed":
            send({"method": "session/update", "params": {"update": {"sessionUpdate": "usage_update", "cost": {"amount": 0.50, "currency": "USD"}}}})
            send_update({"sessionUpdate": "usage_update", "cost": {"amount": -5, "currency": "usd"}})
            send_update({"sessionUpdate": "agent_message_chunk", "content": {"type": "text", "text": "private-dialogue-should-not-persist"}})
            result["usage"] = {"inputTokens": -1, "outputTokens": "NaN", "cachedReadTokens": 0, "totalTokens": 12.5, "modelCalls": None, "cost": {"amount": "bad", "currency": "US"}}
        elif mode == "non-end-turn":
            result = {"stopReason": "max_tokens", "usage": {"inputTokens": 42, "outputTokens": 17, "modelCalls": 1}}
        elif mode == "pilot-usage":
            if role == "coordinator":
                if prior == 0:
                    send_update({"sessionUpdate": "usage_update", "cost": {"amount": 0.10, "currency": "USD"}})
                    result["usage"] = {"inputTokens": 100, "outputTokens": 25, "cachedReadTokens": 0, "modelCalls": 1}
                elif prior == 1:
                    send_update({"sessionUpdate": "usage_update", "cost": {"amount": 0.25, "currency": "USD"}})
                    result["usage"] = {"inputTokens": 150, "outputTokens": 40, "modelCalls": 2}
                else:
                    send_update({"sessionUpdate": "usage_update", "cost": {"amount": 0.35, "currency": "USD"}})
                    result["usage"] = {"inputTokens": 120, "outputTokens": 30, "modelCalls": 1}
            else:
                send_update({"sessionUpdate": "usage_update", "used": 500, "size": 32000})
                if prior == 0:
                    result["usage"] = {"inputTokens": 90, "outputTokens": 15, "thoughtTokens": 20}
                else:
                    result["usage"] = {"inputTokens": 110, "outputTokens": 35, "cachedReadTokens": 10}
        elif mode == "stats-e2e":
            goal = stats_goal()
            if goal == "Completed with partial usage":
                if role == "coordinator":
                    if prior == 0:
                        send_update({"sessionUpdate": "usage_update", "cost": {"amount": 0.10, "currency": "USD"}})
                        result["usage"] = {"inputTokens": 100, "outputTokens": 25, "cachedReadTokens": 0, "modelCalls": 1}
                    elif prior == 1:
                        send_update({"sessionUpdate": "usage_update", "cost": {"amount": 0.25, "currency": "USD"}})
                        result["usage"] = {"inputTokens": 150, "outputTokens": 40, "modelCalls": 2}
                    elif prior == 2:
                        send_update({"sessionUpdate": "usage_update", "cost": {"amount": 0.35, "currency": "USD"}})
                        result["usage"] = {"inputTokens": 120, "outputTokens": 30, "modelCalls": 1}
                    else:
                        send_update({"sessionUpdate": "usage_update", "cost": {"amount": 0.50, "currency": "USD"}})
                        result["usage"] = {"inputTokens": 110, "outputTokens": 20, "modelCalls": 1}
                else:
                    send_update({"sessionUpdate": "usage_update", "used": 500, "size": 32000})
                    if prior == 0:
                        result["usage"] = {"inputTokens": 90, "outputTokens": 15, "thoughtTokens": 20}
                    elif prior == 1:
                        result["usage"] = {"inputTokens": 110, "outputTokens": 35, "cachedReadTokens": 10}
                    else:
                        result["usage"] = {"inputTokens": 70, "outputTokens": 20, "cachedReadTokens": 5}
            elif goal.startswith("Review rework major:"):
                if role == "coordinator":
                    usage = {"inputTokens": 100, "outputTokens": 25, "modelCalls": 1}
                    if prior == 0:
                        usage["cachedReadTokens"] = 0
                    result["usage"] = usage
                else:
                    result["usage"] = {"inputTokens": 200, "outputTokens": 50}
            else:
                send_update({"sessionUpdate": "usage_update", "used": 400, "size": 16000})
    else:
        raise ValueError(method)
    send({"id": call["id"], "result": result})
