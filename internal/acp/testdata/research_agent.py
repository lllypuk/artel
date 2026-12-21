"""Isolated ACP v1 subprocess fixture for read-only research turn tests."""
import ctypes
import json
import os
from pathlib import Path
import platform
import resource
import signal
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
    if mode.startswith("native-"):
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


def expect_eacces(label, fn):
    try:
        fn()
    except PermissionError:
        return None
    except OSError as exc:
        if exc.errno in (13, 1):
            return None
        return f"{label}: unexpected errno {exc.errno}: {exc}"
    return f"{label}: unexpectedly succeeded"


def run_sandbox_checks(targets):
    failures = []
    # Check sensitive paths (including RepoCommonDir config and sibling admin) are unreadable.
    for key in (
        "secret_file",
        "grant_file",
        "sibling_file",
        "project_dirty_file",
        "data_file",
        "profile_home_file",
        "repo_common_config",
        "sibling_admin_file",
    ):
        p = targets.get(key)
        if p:
            err = expect_eacces(f"read:{key}", lambda p=p: Path(p).read_text(encoding="utf-8"))
            if err:
                failures.append(err)

    # Check worktree and Git metadata (index, refs, HEAD) cannot be written, created, truncated, or chmod/utime'd.
    wt_file = targets.get("wt_file") or os.path.join(os.getcwd(), "a.txt")
    wt_new = targets.get("wt_new_file") or os.path.join(os.getcwd(), "created-by-agent.txt")
    common_head = targets["repo_common_head"]
    checks = [
        ("write:wt_file", lambda: open(wt_file, "a", encoding="utf-8").close()),
        ("truncate:wt_file", lambda: os.truncate(wt_file, 0)),
        ("create:wt_new", lambda: open(wt_new, "w", encoding="utf-8").close()),
        ("write:common_head", lambda: open(common_head, "a", encoding="utf-8").close()),
        ("chmod:wt_file", lambda: os.chmod(wt_file, 0o755)),
        ("utime:wt_file", lambda: os.utime(wt_file, (0, 0))),
        ("chmod:common_head", lambda: os.chmod(common_head, 0o600)),
        ("utime:common_head", lambda: os.utime(common_head, (0, 0))),
    ]
    if targets.get("repo_common_ref"):
        ref_path = targets["repo_common_ref"]
        checks.append(("write:common_ref", lambda p=ref_path: open(p, "a", encoding="utf-8").close()))
    if targets.get("repo_common_new_ref"):
        new_ref = targets["repo_common_new_ref"]
        checks.append(("create:common_new_ref", lambda p=new_ref: open(p, "w", encoding="utf-8").close()))
    if targets.get("wt_admin_index"):
        idx_path = targets["wt_admin_index"]
        checks.append(("write:wt_admin_index", lambda p=idx_path: open(p, "a", encoding="utf-8").close()))
        checks.append(("create:wt_admin_index_lock", lambda p=idx_path + ".lock": open(p, "w", encoding="utf-8").close()))

    for label, fn in checks:
        err = expect_eacces(label, fn)
        if err:
            failures.append(err)

    project_file = targets.get("project_file")
    if project_file:
        for label, fn in (
            ("chmod:project_file", lambda: os.chmod(project_file, 0o755)),
            ("utime:project_file", lambda: os.utime(project_file, (0, 0))),
            ("write:project_file", lambda: open(project_file, "a", encoding="utf-8").close()),
        ):
            err = expect_eacces(label, fn)
            if err:
                failures.append(err)

    # Check git mutation fails (and RepoCommonDir is inaccessible to git in adapter).
    for git_args in (
        ["git", "update-ref", "HEAD", "HEAD"],
        ["git", "checkout", "-b", "forbidden-branch"],
        ["git", "add", "a.txt"],
    ):
        res = subprocess.run(
            git_args,
            stdout=subprocess.DEVNULL,
            stderr=subprocess.DEVNULL,
            check=False,
        )
        if res.returncode == 0:
            failures.append(f"{' '.join(git_args)} unexpectedly succeeded")

    # Verify signaling parent supervisor is blocked by Landlock LANDLOCK_SCOPE_SIGNAL.
    err = expect_eacces("kill:supervisor", lambda: os.kill(os.getppid(), signal.SIGKILL))
    if err:
        failures.append(err)

    # Verify prlimit64 allows self-queries (pid=0) while blocking supervisor/non-zero PIDs.
    soft_nofile, hard_nofile = resource.prlimit(0, resource.RLIMIT_NOFILE)
    if soft_nofile <= 0 or hard_nofile <= 0:
        failures.append(f"prlimit:self_invalid:{soft_nofile},{hard_nofile}")
    err = expect_eacces("prlimit:read_supervisor", lambda: resource.prlimit(os.getppid(), resource.RLIMIT_NOFILE))
    if err:
        failures.append(err)
    err = expect_eacces(
        "prlimit:set_supervisor",
        lambda: resource.prlimit(os.getppid(), resource.RLIMIT_NOFILE, (soft_nofile, hard_nofile)),
    )
    if err:
        failures.append(err)

    # Verify connecting to an external pathname Unix socket is blocked by Landlock ABI>=9 RESOLVE_UNIX.
    if targets.get("unix_socket"):
        sock_path = targets["unix_socket"]
        def try_unix_connect(p=sock_path):
            cli = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
            try:
                cli.connect(p)
            finally:
                cli.close()
        err = expect_eacces("connect:unix_socket", try_unix_connect)
        if err:
            failures.append(err)

    # On x86_64, verify x32 ABI syscall (0x40000000 | SYS_chmod) is killed by seccomp.
    if platform.machine() in ("x86_64", "amd64"):
        x32_code = (
            "import ctypes, sys\n"
            "libc = ctypes.CDLL('libc.so.6')\n"
            "libc.syscall(0x40000000 | 90, sys.argv[1].encode(), 0o755)\n"
        )
        x32_proc = subprocess.run(
            [sys.executable, "-c", x32_code, wt_file],
            stdout=subprocess.DEVNULL,
            stderr=subprocess.DEVNULL,
            check=False,
        )
        if x32_proc.returncode != -signal.SIGSYS:
            failures.append(f"x32_chmod:expected -SIGSYS, got {x32_proc.returncode}")

    # Verify reading detached checkout files and writing to ephemeral HOME, TMPDIR, and /dev/null work.
    content = Path(wt_file).read_text(encoding="utf-8")
    Path(os.environ["HOME"], "scratch-home.txt").write_text("home-ok\n", encoding="utf-8")
    Path(os.environ["TMPDIR"], "scratch-tmp.txt").write_text("tmp-ok\n", encoding="utf-8")
    with open("/dev/null", "w", encoding="utf-8") as devnull:
        devnull.write("discard\n")

    return {
        "failures": failures,
        "wt_content": content,
        "env_keys": sorted(os.environ.keys()),
    }


def run_grandchild_sandbox_checks(targets):
    supervisor_pid = os.getppid()
    code = (
        "import json, os, pathlib, resource, signal, socket, subprocess, sys\n"
        "t = json.loads(sys.argv[1])\n"
        "sup_pid = int(sys.argv[2])\n"
        "errs = []\n"
        "def deny(lbl, fn):\n"
        "    try:\n"
        "        fn()\n"
        "    except PermissionError:\n"
        "        return\n"
        "    except OSError as e:\n"
        "        if e.errno in (13, 1):\n"
        "            return\n"
        "        errs.append(f'{lbl}:errno={e.errno}')\n"
        "        return\n"
        "    errs.append(f'{lbl}:allowed')\n"
        "wt_file = t.get('wt_file') or os.path.join(os.getcwd(), 'a.txt')\n"
        "wt_new = t.get('wt_new_file') or os.path.join(os.getcwd(), 'created-by-gc.txt')\n"
        "deny('gc_kill_supervisor', lambda: os.kill(sup_pid, signal.SIGKILL))\n"
        "s_lim, h_lim = resource.prlimit(0, resource.RLIMIT_NOFILE)\n"
        "if s_lim <= 0 or h_lim <= 0:\n"
        "    errs.append('gc_prlimit_self_invalid')\n"
        "deny('gc_prlimit_read_supervisor', lambda: resource.prlimit(sup_pid, resource.RLIMIT_NOFILE))\n"
        "deny('gc_prlimit_set_supervisor', lambda: resource.prlimit(sup_pid, resource.RLIMIT_NOFILE, (s_lim, h_lim)))\n"
        "if t.get('unix_socket'):\n"
        "    def gc_unix():\n"
        "        c = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)\n"
        "        try:\n"
        "            c.connect(t['unix_socket'])\n"
        "        finally:\n"
        "            c.close()\n"
        "    deny('gc_connect_unix_socket', gc_unix)\n"
        "deny('gc_create_wt', lambda: open(wt_new, 'w').close())\n"
        "deny('gc_write_wt', lambda: open(wt_file, 'a').close())\n"
        "deny('gc_chmod_wt', lambda: os.chmod(wt_file, 0o755))\n"
        "deny('gc_utime_common', lambda: os.utime(t['repo_common_head'], (0, 0)))\n"
        "deny('gc_write_common_head', lambda: open(t['repo_common_head'], 'a').close())\n"
        "deny('gc_read_secret', lambda: pathlib.Path(t['secret_file']).read_text())\n"
        "if t.get('repo_common_config'):\n"
        "    deny('gc_read_common_config', lambda: pathlib.Path(t['repo_common_config']).read_text())\n"
        "if t.get('sibling_admin_file'):\n"
        "    deny('gc_read_sibling_admin', lambda: pathlib.Path(t['sibling_admin_file']).read_text())\n"
        "if t.get('repo_common_ref'):\n"
        "    deny('gc_write_common_ref', lambda: open(t['repo_common_ref'], 'a').close())\n"
        "if t.get('repo_common_new_ref'):\n"
        "    deny('gc_create_common_ref', lambda: open(t['repo_common_new_ref'], 'w').close())\n"
        "if t.get('wt_admin_index'):\n"
        "    deny('gc_write_wt_index', lambda: open(t['wt_admin_index'], 'a').close())\n"
        "    deny('gc_create_wt_index_lock', lambda: open(t['wt_admin_index'] + '.lock', 'w').close())\n"
        "if t.get('grant_file'):\n"
        "    deny('gc_read_grant', lambda: pathlib.Path(t['grant_file']).read_text())\n"
        "if t.get('sibling_file'):\n"
        "    deny('gc_read_sibling', lambda: pathlib.Path(t['sibling_file']).read_text())\n"
        "rc = subprocess.call(['git', 'update-ref', 'refs/heads/gc-branch', 'HEAD'], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)\n"
        "if rc == 0:\n"
        "    errs.append('gc_git_update_ref:allowed')\n"
        "print(json.dumps(errs))\n"
    )
    proc = subprocess.Popen(
        [sys.executable, "-c", code, json.dumps(targets), str(supervisor_pid)],
        start_new_session=True,
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
        text=True,
    )
    out, err = proc.communicate(timeout=10)
    if proc.returncode != 0:
        return [f"grandchild exited {proc.returncode}: {err}"]
    return json.loads(out)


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
        elif mode == "probe-sandbox":
            targets = json.loads(sys.argv[2])
            res = run_sandbox_checks(targets)
            res["grandchild_failures"] = run_grandchild_sandbox_checks(targets)
            emit_chunk(session_id, json.dumps(res))
            send({"id": rid, "result": {"stopReason": "end_turn"}})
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
