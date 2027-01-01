"""Isolated end-to-end acceptance for Epic 4a (terminal-independent block reaction).

Proves on isolated substitutes (no real models, no real revmux, no terminal):
1. Exhausted revmux round limit -> work_blocked (block_source=review) ->
   explicit opt-in scoped binding with private 0600 secret -> headless external
   agent receives via scoped SSE, separates ack from analysis, produces strictly
   advisory recommendation (review_round_limit_failed) readable via owner CLI
   (JSON and text) without mutating underlying request/cards/reviews/channel/git
   and without leaking secrets, goal text, channel text, or finding prose.
2. Separate ACP block (acp_turn_stalled) is distinguished from review round-limit
   failure with distinct block_source, classification, and recommended_action.
3. SSE disconnect + duplicate SSE frame replay deduplicates with zero extra
   analysis calls; durable 0600 cursor resumes cleanly.
4. Daemon SIGKILL during analyzing -> RecoverBlockReactions -> unknown
   (daemon_restart); headless agent does NOT blindly retry unknown and emits
   recovery_required; explicit owner resolve --action received allows one clean
   analysis; stuck analyzing can also be fenced to unknown and dismissed.
5. Cleared block -> superseded with zero analysis attempts.
6. Strict access isolation: scoped token rejected on owner/ACP/events/
   notifications/other-binding routes; owner token rejected on scoped routes and
   by `block-reactions agent`; revocation immediately disconnects live agent
   with 401 while preserving saved recommendations for owner reads; existing
   agterm notify_only notification bindings remain separate and intact.
"""
import json
import os
from pathlib import Path
import re
import select
import socket
import subprocess
import sys
import tempfile
import threading
import time
import uuid

from verified_tls import VerifiedHTTPSConnection, connect_tls, fixture_tls, relay_response, request_body

BIN = Path(os.environ["ARTEL_TEST_BIN_DIR"])


class LoopbackProxy:
    """Thread-safe loopback HTTP/SSE proxy with stream drop and duplicate SSE replay injection."""

    def __init__(self, upstream_host, upstream_port):
        self._lock = threading.Lock()
        self._upstream = (upstream_host, upstream_port)
        self._stream_conns = []
        self._dup_frames = []
        self.injected_dup_count = 0
        self._active_socks = set()
        self._closed = False
        self._sock = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
        self._sock.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
        self._sock.bind(("127.0.0.1", 0))
        self._sock.listen(64)
        self._sock.settimeout(0.2)
        self.port = self._sock.getsockname()[1]
        self._tls = fixture_tls(self._sock, (upstream_host, upstream_port))
        self.endpoint = f"https://127.0.0.1:{self.port}"
        self._accept_thread = threading.Thread(target=self._accept_loop, daemon=True)
        self._accept_thread.start()

    def set_upstream(self, host, port):
        with self._lock:
            self._upstream = (host, port)

    def arm_duplicate_sse_frame(self, raw_sse_bytes, count=1):
        with self._lock:
            for _ in range(count):
                self._dup_frames.append(raw_sse_bytes)

    def drop_streams(self):
        with self._lock:
            conns = list(self._stream_conns)
            self._stream_conns.clear()
        for c_sock, u_sock in conns:
            self._shutdown_close(c_sock)
            self._shutdown_close(u_sock)

    def close(self):
        with self._lock:
            self._closed = True
            socks = list(self._active_socks)
            self._active_socks.clear()
            self._stream_conns.clear()
        self._shutdown_close(self._sock)
        for sock in socks:
            self._shutdown_close(sock)
        self._accept_thread.join(timeout=2)

    @staticmethod
    def _shutdown_close(sock):
        for fn in (lambda: sock.shutdown(socket.SHUT_RDWR), sock.close):
            try:
                fn()
            except OSError:
                pass

    def _track(self, sock):
        with self._lock:
            if self._closed:
                return False
            self._active_socks.add(sock)
            return True

    def _untrack(self, sock):
        with self._lock:
            self._active_socks.discard(sock)

    def _accept_loop(self):
        while True:
            with self._lock:
                if self._closed:
                    return
            try:
                client_sock, _ = self._sock.accept()
            except socket.timeout:
                continue
            except OSError:
                return
            if not self._track(client_sock):
                self._shutdown_close(client_sock)
                return
            threading.Thread(target=self._handle_client, args=(client_sock,), daemon=True).start()

    @staticmethod
    def _recv_until_headers(sock):
        buf = bytearray()
        sock.settimeout(5.0)
        while True:
            idx = buf.find(b"\r\n\r\n")
            if idx != -1:
                sock.settimeout(None)
                return bytes(buf[: idx + 4]), bytes(buf[idx + 4 :])
            chunk = sock.recv(65536)
            if not chunk:
                return None, b""
            buf.extend(chunk)
            if len(buf) > 256 * 1024:
                return None, b""

    @staticmethod
    def _rewrite_request_headers(raw_head, up_host, up_port):
        text = raw_head[:-4].decode("latin1")
        lines = text.split("\r\n")
        req_line = lines[0]
        target = req_line.split(" ", 2)[1] if len(req_line.split(" ", 2)) >= 2 else ""
        path_only = target.split("?", 1)[0]
        is_stream = path_only.endswith("/stream")
        out = [req_line]
        saw_conn = False
        for line in lines[1:]:
            lower = line.lower()
            if lower.startswith("host:"):
                out.append(f"Host: {up_host}:{up_port}")
            elif lower.startswith("connection:"):
                out.append("Connection: close")
                saw_conn = True
            else:
                out.append(line)
        if not saw_conn:
            out.append("Connection: close")
        return ("\r\n".join(out) + "\r\n\r\n").encode("latin1"), is_stream

    def _handle_client(self, client_sock):
        upstream_sock = None
        stream_pair = None
        try:
            raw_client = client_sock
            raw_client.settimeout(5.0)
            client_sock = self._tls.wrap_socket(raw_client, server_side=True)
            self._untrack(raw_client)
            if not self._track(client_sock):
                return
            req_head, req_rest = self._recv_until_headers(client_sock)
            if req_head is None:
                return
            with self._lock:
                if self._closed:
                    return
                up_host, up_port = self._upstream
            rewritten, is_stream = self._rewrite_request_headers(req_head, up_host, up_port)
            upstream_sock = connect_tls(up_host, up_port)
            upstream_sock.settimeout(None)
            if not self._track(upstream_sock):
                return
            upstream_sock.sendall(rewritten + request_body(client_sock, req_head, req_rest))

            resp_head, resp_rest = self._recv_until_headers(upstream_sock)
            if resp_head is None:
                return
            dup_wire = b""
            if is_stream and resp_head.startswith(b"HTTP/1.1 200"):
                stream_pair = (client_sock, upstream_sock)
                with self._lock:
                    self._stream_conns.append(stream_pair)
                    if self._dup_frames:
                        dup = self._dup_frames.pop(0)
                        self.injected_dup_count += 1
                        if b"\r\ntransfer-encoding: chunked" in resp_head.lower():
                            dup_wire = f"{len(dup):x}\r\n".encode("ascii") + dup + b"\r\n"
                        else:
                            dup_wire = dup
            client_sock.sendall(resp_head + dup_wire + resp_rest)
            relay_response(client_sock, upstream_sock)
        except OSError:
            pass
        finally:
            if stream_pair is not None:
                with self._lock:
                    if stream_pair in self._stream_conns:
                        self._stream_conns.remove(stream_pair)
            if upstream_sock is not None:
                self._untrack(upstream_sock)
                self._shutdown_close(upstream_sock)
            self._untrack(client_sock)
            self._shutdown_close(client_sock)


class NdjsonProcess:
    """Manages a headless long-running NDJSON CLI subprocess (stdin=DEVNULL, no TTY)."""

    def __init__(self, args, env, name):
        self.name = name
        self._lock = threading.Lock()
        self._records = []
        self._stderr_lines = []
        self.proc = subprocess.Popen(
            args,
            env=env,
            stdin=subprocess.DEVNULL,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
            bufsize=1,
        )
        self._out_thread = threading.Thread(target=self._read_stdout, daemon=True)
        self._err_thread = threading.Thread(target=self._read_stderr, daemon=True)
        self._out_thread.start()
        self._err_thread.start()

    def _read_stdout(self):
        try:
            for line in self.proc.stdout:
                stripped = line.rstrip("\r\n")
                if not stripped:
                    continue
                parsed = json.loads(stripped)
                with self._lock:
                    self._records.append((stripped, parsed))
        except Exception as exc:
            with self._lock:
                self._stderr_lines.append(f"stdout reader error: {exc}")

    def _read_stderr(self):
        try:
            for line in self.proc.stderr:
                with self._lock:
                    self._stderr_lines.append(line.rstrip("\r\n"))
        except Exception:
            pass

    def events(self):
        with self._lock:
            return [item[1] for item in self._records]

    def raw_lines(self):
        with self._lock:
            return [item[0] for item in self._records]

    def stderr_text(self):
        with self._lock:
            return "\n".join(self._stderr_lines)

    def wait_exit(self, timeout=10.0):
        rc = self.proc.wait(timeout=timeout)
        self._out_thread.join(timeout=2)
        self._err_thread.join(timeout=2)
        return rc

    def stop(self, check_rc=True):
        if self.proc.poll() is None:
            self.proc.terminate()
            try:
                self.proc.wait(timeout=10)
            except subprocess.TimeoutExpired:
                self.proc.kill()
                self.proc.wait(timeout=5)
        self._out_thread.join(timeout=2)
        self._err_thread.join(timeout=2)
        if check_rc:
            rc = self.proc.returncode
            assert rc == 0, f"{self.name} exited with {rc}: {self.stderr_text()}"


def wait_until(predicate, timeout=20.0, message="condition timed out"):
    deadline = time.monotonic() + timeout
    last_err = None
    while time.monotonic() < deadline:
        try:
            val = predicate()
            if val:
                return val
        except AssertionError as exc:
            last_err = exc
        time.sleep(0.05)
    if last_err is not None:
        raise AssertionError(f"{message}: {last_err}")
    raise AssertionError(message)


class BlockReactionsAcceptance:
    def __init__(self, root):
        self.root = root
        self.review_repo = root / "review-repo"
        self.acp_repo = root / "acp-repo"
        self.data_dir = root / "data"
        self.token = root / "private/owner.token"
        self.config = root / "private/acp.json"
        self.revmux_log = root / "revmux-log.jsonl"
        self.agent_bin = root / "bin/fake-acp-agent"
        self.revmux_bin = root / "bin/fake-revmux"
        for name in ("review-repo", "acp-repo", "data", "private", "owner-home", "agent-home", "coordinator", "developer", "tmp", "bin", "revmux-config", "revmux-home"):
            (root / name).mkdir(mode=0o700)
        self.owner_env = {
            "PATH": "/usr/bin:/bin",
            "HOME": str(root / "owner-home"),
            "TMPDIR": str(root / "tmp"),
            "GIT_CONFIG_NOSYSTEM": "1",
        }
        # External agent environment: NO terminal (no TERM, no AGTERM_*), NO owner HOME/XDG.
        self.external_agent_env = {
            "PATH": "/usr/bin:/bin",
            "HOME": str(root / "agent-home"),
            "TMPDIR": str(root / "tmp"),
        }
        for repo in (self.review_repo, self.acp_repo):
            self.git(repo, "init", "-q")
            (repo / "README.txt").write_text("base\n", encoding="utf-8")
            self.git(repo, "add", "README.txt")
            self.git(repo, "-c", "user.name=Owner", "-c", "user.email=owner@example.invalid", "commit", "-qm", "base")
        self.daemon_proc = None
        self.daemon_port = None
        self.proxy = None
        self.active_agents = []
        self.goal_canary = "SECRET_GOAL_CANARY_98234"
        self.channel_canary = "SECRET_CHANNEL_CANARY_77411"
        self.finding_canary = "SECRET_FINDING_PROSE_55192"

    def git(self, repo, *args):
        return subprocess.check_output(["git", *args], cwd=repo, env=self.owner_env, text=True, timeout=5)

    def write_fake_revmux(self):
        python_bin = os.path.realpath(sys.executable)
        script = f"""#!{python_bin}
import json, os, re, sys
from pathlib import Path

argv = sys.argv[1:]
def flag_val(prefix):
    for a in argv:
        if a.startswith(prefix):
            return a[len(prefix):]
    return ""

task = flag_val("--task=")
run_name = flag_val("--run=")
tasks_dir = flag_val("--tasks-dir=")
profile = flag_val("--profile=")

if argv and argv[-1] == "config":
    print(json.dumps({{"profiles": [{{"name": profile, "roster": [{{"executor": "agy"}}], "stages": [{{"executor": "codex"}}]}}]}}))
    sys.exit(0)

if argv and argv[-1] == "new":
    task_dir = os.path.join(tasks_dir, task)
    round_dir = os.path.join(task_dir, run_name)
    input_dir = os.path.join(round_dir, "input")
    os.makedirs(input_dir, exist_ok=True)
    task_file = os.path.join(task_dir, "task.md")
    created = ["round_dir", "input_dir"]
    if not os.path.exists(task_file):
        Path(task_file).write_text("# template\\n", encoding="utf-8")
        created.extend(["task_dir", "task_file"])
    print(json.dumps({{
        "task_dir": task_dir,
        "task_file": task_file,
        "round_dir": round_dir,
        "input_dir": input_dir,
        "scope": os.path.join(input_dir, "scope.md"),
        "goal": os.path.join(input_dir, "goal.md"),
        "created": created,
    }}))
    sys.exit(0)

input_dir = Path(tasks_dir) / task / run_name / "input"
scope = (input_dir / "scope.md").read_text(encoding="utf-8")
base_m = re.search(r"- Base: `([0-9a-f]+)`", scope)
head_m = re.search(r"- Head: `([0-9a-f]+)`", scope)
assert base_m and head_m, scope
with open({repr(str(self.revmux_log))}, "a", encoding="utf-8") as f:
    f.write(json.dumps({{"run": run_name, "profile": profile, "base": base_m.group(1), "head": head_m.group(1)}}) + "\\n")

# Always fail with 1 major + 1 minor finding containing canary prose so round limit (2) is exhausted.
print(json.dumps({{
    "scope": {{"task": task, "run": run_name}},
    "sources": {{"expected": 2, "reported": 2, "degraded": [], "agents": [{{"name": "reviewer", "degraded": False}}, {{"name": "peer", "degraded": False}}]}},
    "findings": [
        {{
            "id": "major-1", "file": "work.txt", "line": 1, "end_line": 1,
            "severity": "major", "confidence": 95, "title": "Blocking bug",
            "body": "Detailed prose: {self.finding_canary}", "fix": "Fix bug",
            "verdict": "confirmed", "reason": "verified",
            "sources": ["reviewer"], "lenses": ["bugs"]
        }},
        {{
            "id": "minor-1", "file": "work.txt", "line": 1, "end_line": 1,
            "severity": "minor", "confidence": 75, "title": "Style note",
            "body": "Minor note", "fix": "Optional",
            "verdict": "confirmed", "reason": "verified",
            "sources": ["peer"], "lenses": ["quality"]
        }}
    ],
    "open_questions": [],
    "gate_passed": False,
    "gating_count": 1,
}}))
sys.exit(1)
"""
        self.revmux_bin.write_text(script, encoding="utf-8")
        self.revmux_bin.chmod(0o700)

    def write_fake_acp_agent(self):
        python_bin = os.path.realpath(sys.executable)
        script = f"""#!{python_bin}
import json, os, subprocess, sys
from pathlib import Path

role = os.environ["ARTEL_ACP_PARTICIPANT"]
session_id = "sess-1"

def send(data):
    print(json.dumps({{"jsonrpc": "2.0", **data}}), flush=True)

def cli(command, *args):
    return json.loads(subprocess.check_output(
        [os.environ["ARTEL_ACP_CLI"], "requests", command, "--endpoint",
         os.environ["ARTEL_ACP_ENDPOINT"], *args], text=True, timeout=15))

def handle_prompt():
    req = cli("show")
    cards = cli("cards")["items"]
    goal = req["goal"]

    if "ACP_STALL_SCENARIO" in goal:
        if role == "coordinator" and req["state"] == "todo":
            cli("start")
            cli("add-card", "--title", "Stalling card")
            return
        # Developer stalls intentionally without handoff -> triggers acp_turn_stalled!
        return

    if "CLEARED_BLOCK_SCENARIO" in goal:
        if role == "coordinator" and req["state"] == "todo":
            cli("start")
            cli("add-card", "--title", "Cleared card")
            return
        if role != "coordinator":
            msgs = cli("channel")["items"]
            if any(m["author"] == "owner" for m in msgs):
                card = cli("card", "--card", role)
                if card["state"] == "planned":
                    card = cli("move", "--card", role, "--state", "development", "--expected-version", str(card["version"]))
                Path("cleared.txt").write_text("done\\n", encoding="utf-8")
                subprocess.run(["git", "add", "cleared.txt"], check=True)
                subprocess.run(["git", "-c", "user.name=Dev", "-c", "user.email=dev@example.invalid",
                                "commit", "-qm", "cleared work", "--", "cleared.txt"], check=True)
                sha = subprocess.check_output(["git", "rev-parse", "HEAD"], text=True).strip()
                cli("move", "--card", role, "--state", "review", "--expected-version", str(card["version"]), "--revision", sha)
                return
            # First turn stalls without handoff -> triggers work_blocked; later owner wakes it.
            return
        # Coordinator accepts reviewed card and closes request.
        for c in cards:
            if c["state"] == "review" and c.get("review_status") in ("pending_review", "reverify_required"):
                cli("move", "--card", c["id"], "--state", "review", "--review-action", "accept", "--expected-version", str(c["version"]), "--reason", "ok")
                return
        if all(c["state"] == "review" and c.get("review_status") == "accepted" for c in cards):
            tip = subprocess.check_output(["git", "rev-parse", "HEAD"], text=True).strip()
            cv = [f"{{c['id']}}@{{c['version']}}" for c in cards]
            args = []
            for item in cv:
                args.extend(["--card-version", item])
            cli("close", "--revision", tip, "--verification", "verified", "--summary", "Closed after wake", *args)
        return

    # Review round-limit exhaustion scenario:
    if role == "coordinator":
        if req["state"] == "todo":
            cli("start")
            c1 = cli("add-card", "--title", "Implement feature")
            cli("message", "--recipient", c1["id"], "--text", "Context: {self.channel_canary}")
            return
        for c in cards:
            if c["state"] == "review" and c.get("review_status") in ("pending_review", "reverify_required"):
                cli("move", "--card", c["id"], "--state", "review", "--review-action", "accept", "--expected-version", str(c["version"]), "--reason", "Checked")
                return
        reviews = cli("reviews")["items"]
        tip = subprocess.check_output(["git", "rev-parse", "HEAD"], text=True).strip()
        args = []
        for c in cards:
            args.extend(["--card-version", f"{{c['id']}}@{{c['version']}}"])
        if not reviews:
            cli("request-review", "--revision", tip, "--verification", "verified round 1", *args)
            return
        latest = cli("review", "--review", reviews[-1]["id"])
        if latest["state"] == "failed":
            if latest["head_revision"] != tip:
                cli("request-review", "--revision", tip, "--verification", "verified round 2", *args)
                return
            c0 = cards[0]
            cli("move", "--card", c0["id"], "--state", "review", "--review-action", "rework", "--expected-version", str(c0["version"]), "--reason", "Fix finding")
            cli("message", "--recipient", c0["id"], "--text", "Retry fix: {self.channel_canary}")
            return
    else:
        card = cli("card", "--card", role)
        rework_mode = card["state"] == "review" and card.get("review_status") == "rework_requested"
        if card["state"] == "planned":
            card = cli("move", "--card", role, "--state", "development", "--expected-version", str(card["version"]))
        ver = len(Path("work.txt").read_text(encoding="utf-8").splitlines()) + 1 if Path("work.txt").exists() else 1
        Path("work.txt").write_text(f"attempt-{{ver}}\\n" * ver, encoding="utf-8")
        subprocess.run(["git", "add", "work.txt"], check=True)
        subprocess.run(["git", "-c", "user.name=Dev", "-c", "user.email=dev@example.invalid",
                        "commit", "-qm", f"dev commit {{ver}}", "--", "work.txt"], check=True)
        sha = subprocess.check_output(["git", "rev-parse", "HEAD"], text=True).strip()
        if rework_mode:
            cli("move", "--card", role, "--state", "review", "--review-action", "resubmit", "--expected-version", str(card["version"]), "--revision", sha)
        else:
            cli("move", "--card", role, "--state", "review", "--expected-version", str(card["version"]), "--revision", sha)

for raw in sys.stdin:
    msg = json.loads(raw)
    method = msg.get("method")
    req_id = msg.get("id")
    model = "fake-model"
    opts = [{{"id": "model", "type": "select", "currentValue": model, "options": [{{"value": model, "name": model}}]}}]
    if method == "initialize":
        send({{"id": req_id, "result": {{"protocolVersion": 1}}}})
    elif method == "session/new":
        send({{"id": req_id, "result": {{"sessionId": session_id, "configOptions": opts}}}})
    elif method == "session/set_config_option":
        send({{"id": req_id, "result": {{"configOptions": opts}}}})
    elif method == "session/prompt":
        handle_prompt()
        send({{"id": req_id, "result": {{"stopReason": "end_turn"}}}})
"""
        self.agent_bin.write_text(script, encoding="utf-8")
        self.agent_bin.chmod(0o700)

    def start_daemon(self, configured=True):
        args = [
            str(BIN / "arteld"),
            "--listen", "127.0.0.1:0",
            "--data-dir", str(self.data_dir),
            "--token-file", str(self.token),
        ]
        if configured:
            args.extend(["--acp-config", str(self.config)])
        self.daemon_proc = subprocess.Popen(
            args,
            env=self.owner_env,
            stdin=subprocess.DEVNULL,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
        )
        assert select.select([self.daemon_proc.stdout], [], [], 10)[0], "arteld startup timed out"
        line = self.daemon_proc.stdout.readline().strip()
        match = re.fullmatch(r"arteld: listening (127\.0\.0\.1):([0-9]+)", line)
        assert match, f"unexpected arteld output: {line!r} stderr={self.daemon_proc.stderr.read() if self.daemon_proc.poll() is not None else ''}"
        self.daemon_port = int(match[2])
        if self.proxy is None:
            self.proxy = LoopbackProxy("127.0.0.1", self.daemon_port)
        else:
            self.proxy.set_upstream("127.0.0.1", self.daemon_port)
        wait_until(lambda: self.healthz(), timeout=5.0, message="daemon /healthz failed")

    def stop_daemon(self, sigkill=False):
        if self.daemon_proc is None:
            return
        if self.daemon_proc.poll() is None:
            if sigkill:
                self.daemon_proc.kill()
            else:
                self.daemon_proc.terminate()
            self.daemon_proc.wait(timeout=10)
        self.daemon_proc = None

    def healthz(self):
        conn = VerifiedHTTPSConnection("127.0.0.1", self.daemon_port, timeout=2)
        try:
            conn.request("GET", "/healthz")
            resp = conn.getresponse()
            resp.read()
            return resp.status == 200
        except OSError:
            return False
        finally:
            conn.close()

    def owner_token(self):
        return self.token.read_text(encoding="utf-8").strip()

    def http_call(self, token, method, path, body=None, idempotency_key=None):
        conn = VerifiedHTTPSConnection("127.0.0.1", self.daemon_port, timeout=5)
        try:
            headers = {"Authorization": f"Bearer {token}", "Accept": "application/json"}
            payload = None
            if body is not None:
                payload = json.dumps(body).encode("utf-8")
                headers["Content-Type"] = "application/json"
            if idempotency_key:
                headers["Idempotency-Key"] = idempotency_key
            conn.request(method, path, body=payload, headers=headers)
            resp = conn.getresponse()
            raw = resp.read().decode("utf-8")
            parsed = json.loads(raw) if raw else None
            return resp.status, parsed
        finally:
            conn.close()

    def run_cli(self, *args, env=None, expect_rc=0, parse_json=True):
        res = subprocess.run(
            [str(BIN / "artelctl"), *args],
            env=env or self.owner_env,
            stdin=subprocess.DEVNULL,
            capture_output=True,
            text=True,
            timeout=15,
            check=False,
        )
        assert res.returncode == expect_rc, (
            f"artelctl {args} expected rc={expect_rc}, got {res.returncode}\n"
            f"stdout={res.stdout}\nstderr={res.stderr}"
        )
        if parse_json:
            return json.loads(res.stdout), res.stderr
        return res.stdout, res.stderr

    def owner_cli(self, group, sub, *args, expect_rc=0, parse_json=True):
        if group == "requests" and sub == "create" and "--protocol" not in args and "--execution-mode" not in args:
            args = (*args, "--protocol", "review_flow_v1")
        return self.run_cli(
            group, sub,
            "--endpoint", self.proxy.endpoint,
            "--token-file", str(self.token),
            *args,
            expect_rc=expect_rc,
            parse_json=parse_json,
        )

    def start_headless_agent(self, binding_id, token_file, cursor_file, handler_id):
        proc = NdjsonProcess(
            [
                str(BIN / "artelctl"), "block-reactions", "agent",
                "--endpoint", self.proxy.endpoint,
                "--binding", binding_id,
                "--binding-token-file", str(token_file),
                "--cursor-file", str(cursor_file),
                "--handler-id", handler_id,
                "--retry-interval", "200ms",
                "--analyze-timeout", "5s",
            ],
            env=self.external_agent_env,
            name=f"agent-{handler_id}",
        )
        self.active_agents.append(proc)
        wait_until(
            lambda: any(ev.get("type") == "stream_connected" for ev in proc.events()),
            timeout=10.0,
            message=f"{handler_id} did not connect to scoped SSE stream: {proc.stderr_text()}",
        )
        return proc

    def write_acp_config(self, review_proj_id, acp_proj_id):
        python_bin = os.path.realpath(sys.executable)
        profiles = {
            "coordinator": {
                "command": [python_bin, "-B", str(self.agent_bin)],
                "home": str(self.root / "coordinator"),
                "model": "fake-model",
            },
            "developer": {
                "command": [python_bin, "-B", str(self.agent_bin)],
                "home": str(self.root / "developer"),
                "model": "fake-model",
            },
        }
        review_profiles = dict(profiles)
        review_profiles["review"] = {
            "binary": str(self.revmux_bin),
            "config_dir": str(self.root / "revmux-config"),
            "home": str(self.root / "revmux-home"),
            "path_dirs": [str(Path(python_bin).parent)],
            "timeout_seconds": 30,
            "initial_profile": "hybrid",
            "confirm_profile": "hybrid-final",
            "max_rounds": 5,
        }
        cfg = {
            "artelctl": str(BIN / "artelctl"),
            "projects": {
                review_proj_id: review_profiles,
                acp_proj_id: profiles,
            },
        }
        self.config.write_text(json.dumps(cfg, indent=2), encoding="utf-8")
        self.config.chmod(0o600)

    def close_externally_completed_review_request(self, req_id, project_id, reviews):
        events_path = f"/acp/v1/events?request_id={req_id}"
        owner = self.owner_token()
        status, page = self.http_call(owner, "GET", events_path)
        assert status == 200 and not page["has_more"], page
        before_events = page["events"]
        block = next(e for e in reversed(before_events) if e["kind"] == "work_blocked")
        revision = reviews["items"][-1]["head_revision"]
        payload = {
            "reason": "Resolved after the revmux round limit",
            "revision": revision,
            "block_event_id": block["event_id"],
        }
        path = f"/acp/v1/requests/{req_id}/close-external"
        key = str(uuid.uuid4())
        assert self.http_call(owner, "PUT", path, payload, key)[0] == 409
        self.owner_cli("requests", "external-completion", "--request", req_id, "--revision", revision)
        assert self.http_call(owner, "PUT", path, {**payload, "reason": "  "}, key)[0] == 400
        assert self.http_call(owner, "PUT", path, {**payload, "revision": "f" * 40}, key)[0] == 409
        assert self.http_call(owner, "PUT", path, {**payload, "block_event_id": str(uuid.uuid4())}, key)[0] == 409
        before, _ = self.owner_cli("stats", "request", "--request", req_id)
        assert before["flow"]["state"] == "in_progress" and len(before["live"]["blocked"]) == 1, before
        cards, _ = self.owner_cli("requests", "cards", "--request", req_id)
        decisions, _ = self.owner_cli("requests", "decisions", "--request", req_id)
        rounds = self.revmux_log.read_text(encoding="utf-8")
        flags = ("--request", req_id, "--revision", revision, "--reason", payload["reason"],
                 "--block-event-id", block["event_id"], "--request-id", key)
        receipt, _ = self.owner_cli("requests", "close-external", *flags)
        assert receipt["request_id"] == req_id and receipt["closed_at"], receipt
        assert all(receipt[key] == value for key, value in payload.items()), receipt

        self.stop_daemon(sigkill=True)
        self.start_daemon()
        assert self.http_call(owner, "PUT", path, payload, key) == (200, receipt)
        assert self.http_call(owner, "PUT", path, {**payload, "reason": "different"}, key)[0] == 409
        assert self.http_call(owner, "PUT", path, payload, str(uuid.uuid4()))[0] == 409
        self.owner_cli("requests", "message", "--request", req_id, "--recipient", "coordinator",
                       "--text", "Stale wake-up", expect_rc=1, parse_json=False)
        status, page = self.http_call(owner, "GET", events_path)
        assert status == 200 and page["events"][:-1] == before_events, page
        event = page["events"][-1]
        assert event["kind"] == "request_closed_external" and event["occurred_at"] == receipt["closed_at"], event
        assert set(event) == {"kind", "occurred_at", "event_id", "seq", "instance_id", "request_id", "project_id"}, event
        after, _ = self.owner_cli("requests", "show", "--request", req_id)
        assert after["state"] == "closed_external" and after["external_closure"] == receipt and after["result"] is None, after
        assert self.owner_cli("requests", "reviews", "--request", req_id)[0] == reviews
        assert self.owner_cli("requests", "cards", "--request", req_id)[0] == cards
        assert self.owner_cli("requests", "decisions", "--request", req_id)[0] == decisions
        status, overview = self.http_call(owner, "GET", "/v1/overview")
        assert status == 200, overview
        assert all(r["id"] != req_id for r in overview["open_requests"] + overview["queued_requests"])
        assert any(r["id"] == req_id and r["state"] == "closed_external" for r in overview["done_requests"])
        after, _ = self.owner_cli("stats", "request", "--request", req_id)
        assert after["flow"]["external_closed_at"] == receipt["closed_at"] and after["flow"]["completed_at"] is None, after
        assert not any(after["live"][name] for name in ("running", "queued", "blocked", "waiting_for_owner")), after
        assert after["reliability"]["total_turns"] == before["reliability"]["total_turns"], after
        project, _ = self.owner_cli("stats", "project", "--project", project_id)
        assert project["flow"]["requests_backlog"]["total"] == project["flow"]["requests_completed"] == 0, project
        assert project["autonomy"]["completed_requests"] == 0 and project["live"]["counts"]["blocked_requests"] == 0, project
        assert self.revmux_log.read_text(encoding="utf-8") == rounds

    def run(self):
        try:
            self.write_fake_revmux()
            self.write_fake_acp_agent()

            # Bootstrap projects before loading ACP config.
            self.start_daemon(configured=False)
            rev_proj, _ = self.owner_cli("projects", "register", "--name", "Revmux Pilot", "--root", str(self.review_repo), "--review-mode", "revmux")
            acp_proj, _ = self.owner_cli("projects", "register", "--name", "ACP Pilot", "--root", str(self.acp_repo), "--review-mode", "coordinator")
            self.stop_daemon()

            self.write_acp_config(rev_proj["id"], acp_proj["id"])
            self.start_daemon(configured=True)

            # 1. Primary scenario: exhausted revmux round limit (5/5 hard ceiling) -> headless external agent.
            req1, _ = self.owner_cli("requests", "create", "--project", rev_proj["id"], "--goal", f"Review round limit pilot: {self.goal_canary}")
            req1_id = req1["id"]

            # Keep an existing agterm notify_only binding on the same request to verify independence.
            agterm_session = str(uuid.uuid4())
            notif_binding, _ = self.owner_cli("notifications", "bind", "--request", req1_id, "--client", "agterm", "--session", agterm_session)
            assert notif_binding["status"] == "active", notif_binding

            b1_token_file = self.root / "private/binding-review.token"
            b1_cursor_file = self.root / "private/binding-review.cursor.json"
            b1_stdout, b1_stderr = self.owner_cli(
                "block-reactions", "bind",
                "--request", req1_id,
                "--recipient", "external-triage",
                "--binding-token-file", str(b1_token_file),
                parse_json=False,
            )
            b1 = json.loads(b1_stdout)
            b1_token = b1_token_file.read_text(encoding="utf-8").strip()
            assert (b1_token_file.stat().st_mode & 0o777) == 0o600
            assert b1_token.startswith("artel_br1_") and len(b1_token) == 74, b1_token
            assert b1_token not in b1_stdout and b1_token not in b1_stderr
            assert "verifier" not in b1_stdout and "token" not in b1_stdout.lower()

            # Start headless external agent WITHOUT terminal or owner token.
            agent1 = self.start_headless_agent(b1["id"], b1_token_file, b1_cursor_file, "headless-review-triage")

            # Wait until revmux 5/5 round limit is reached and headless agent produces advisory recommendation.
            def wait_req1_recommended():
                page, _ = self.owner_cli("block-reactions", "list", "--request", req1_id)
                items = page["reactions"]
                return items[0] if items and items[0]["state"] == "recommended" else None

            rx1 = wait_until(wait_req1_recommended, timeout=35.0, message="review 5/5 round limit reaction did not reach recommended")
            assert rx1["block_source"] == "review", rx1
            assert rx1["attempt_count"] == 1, rx1
            rec1 = rx1["recommendation"]
            assert rec1 is not None and rec1["advisory_only"] is True, rec1
            assert rec1["classification"] == "review_round_limit_failed", rec1
            assert rec1["recommended_action"] == "inspect_review_findings", rec1
            assert "round 5 of 5" in rec1["cause_summary"].lower(), rec1
            assert "gating_count=1" in rec1["cause_summary"], rec1
            assert rx1["review_id"] in rec1["action_summary"], rec1
            assert len(rec1["options"]) >= 2, rec1
            assert any(ref == f"review:{rx1['review_id']}" for ref in rec1["evidence_refs"]), rec1
            rec1_advice = (rec1["action_summary"] + " " + " ".join(o["label"] + " " + o["summary"] for o in rec1["options"])).lower()
            for impossible in ("raise", "increase", "adjust the configured round limit", "adjust the round limit"):
                assert impossible not in rec1_advice, f"5/5 recommendation must not suggest raising ceiling ({impossible!r}): {rec1}"

            # Verify stage separation in agent NDJSON events (received -> started -> recorded).
            wait_until(
                lambda: [e["type"] for e in agent1.events() if e.get("reaction_id") == rx1["id"]] == ["reaction_received", "analysis_started", "analysis_recorded"],
                timeout=5.0,
                message=f"agent1 did not emit full stage sequence for {rx1['id']}: {[e['type'] for e in agent1.events() if e.get('reaction_id') == rx1['id']]}",
            )

            # Verify owner CLI show in both JSON and human-readable text formats.
            show1_json, _ = self.owner_cli("block-reactions", "show", "--reaction", rx1["id"], "--format", "json")
            assert show1_json["reaction"]["id"] == rx1["id"]
            assert len(show1_json["attempts"]) == 1 and show1_json["attempts"][0]["state"] == "recommended"
            show1_text, _ = self.owner_cli("block-reactions", "show", "--reaction", rx1["id"], "--format", "text", parse_json=False)
            assert "review_round_limit_failed" in show1_text and "inspect_review_findings" in show1_text and "Advisory only: true" in show1_text, show1_text

            # Verify zero leakage of goal/channel/finding prose/tokens/paths into scoped context, recommendation, and NDJSON logs.
            st_ctx, ctx1 = self.http_call(b1_token, "GET", f"/acp/v1/block-reaction-bindings/{b1['id']}/reactions/{rx1['id']}/context")
            assert st_ctx == 200, (st_ctx, ctx1)
            combined_external = json.dumps(ctx1) + json.dumps(rec1) + "\n".join(agent1.raw_lines()) + agent1.stderr_text()
            for forbidden in (self.goal_canary, self.channel_canary, self.finding_canary, self.owner_token(), b1_token, str(self.root)):
                assert forbidden not in combined_external, f"leaked {forbidden!r} into external output"

            # Verify underlying work was NOT mutated: request still in_progress, exactly 5 failed revmux rounds, no close/new commits.
            req1_after, _ = self.owner_cli("requests", "show", "--request", req1_id)
            assert req1_after["state"] == "in_progress" and req1_after["result"] is None, req1_after
            reviews1, _ = self.owner_cli("requests", "reviews", "--request", req1_id)
            assert len(reviews1["items"]) == 5 and all(r["state"] == "failed" for r in reviews1["items"]), reviews1
            assert len(self.revmux_log.read_text(encoding="utf-8").splitlines()) == 5
            # Verify agterm notification binding is still intact and separate.
            notif_b_after, _ = self.owner_cli("notifications", "binding", "--request", req1_id)
            assert notif_b_after["id"] == notif_binding["id"] and notif_b_after["status"] == "active"

            # 2. SSE disconnect + duplicate SSE frame replay -> zero extra analysis attempts!
            st_ev, ev_page = self.http_call(b1_token, "GET", f"/acp/v1/block-reaction-bindings/{b1['id']}/events?after=0&limit=10")
            assert st_ev == 200 and len(ev_page["events"]) >= 1, (st_ev, ev_page)
            last_ev = ev_page["events"][-1]
            dup_sse = f"id: {last_ev['seq']}\nevent: {last_ev['kind']}\ndata: {json.dumps(last_ev)}\n\n".encode("utf-8")
            connects_before = sum(1 for e in agent1.events() if e.get("type") == "stream_connected")
            self.proxy.arm_duplicate_sse_frame(dup_sse, count=1)
            self.proxy.drop_streams()
            wait_until(
                lambda: sum(1 for e in agent1.events() if e.get("type") == "stream_connected") > connects_before,
                timeout=10.0,
                message="agent1 did not reconnect after stream drop",
            )
            time.sleep(0.4)
            assert self.proxy.injected_dup_count == 1, f"expected duplicate SSE frame to be injected on reconnect, got {self.proxy.injected_dup_count}"
            show1_after_replay, _ = self.owner_cli("block-reactions", "show", "--reaction", rx1["id"])
            assert show1_after_replay["reaction"]["attempt_count"] == 1, show1_after_replay
            types_after_replay = [e["type"] for e in agent1.events() if e.get("reaction_id") == rx1["id"]]
            assert types_after_replay == ["reaction_received", "analysis_started", "analysis_recorded"], types_after_replay
            assert (b1_cursor_file.stat().st_mode & 0o777) == 0o600

            # 3. Separate ACP failure scenario -> distinct classification & recommendation.
            req2, _ = self.owner_cli("requests", "create", "--project", acp_proj["id"], "--goal", f"ACP_STALL_SCENARIO {self.goal_canary}")
            req2_id = req2["id"]
            b2_token_file = self.root / "private/binding-acp.token"
            b2_cursor_file = self.root / "private/binding-acp.cursor.json"
            b2, _ = self.owner_cli(
                "block-reactions", "bind",
                "--request", req2_id,
                "--recipient", "external-acp-triage",
                "--binding-token-file", str(b2_token_file),
            )
            b2_token = b2_token_file.read_text(encoding="utf-8").strip()
            agent2 = self.start_headless_agent(b2["id"], b2_token_file, b2_cursor_file, "headless-acp-triage")

            def wait_req2_recommended():
                page, _ = self.owner_cli("block-reactions", "list", "--request", req2_id)
                items = page["reactions"]
                return items[0] if items and items[0]["state"] == "recommended" else None

            rx2 = wait_until(wait_req2_recommended, timeout=20.0, message="ACP stall reaction did not reach recommended")
            assert rx2["block_source"] == "acp", rx2
            assert rx2["recommendation"]["classification"] == "acp_turn_stalled", rx2
            assert rx2["recommendation"]["recommended_action"] == "inspect_acp_block", rx2
            assert rx2["recommendation"]["classification"] != rx1["recommendation"]["classification"]

            # 4. Access boundary matrix (scoped token vs owner/other-binding/core routes; owner token rejected on scoped/agent).
            for method, path in (
                ("GET", "/v1/snapshot"),
                ("GET", "/v1/projects"),
                ("GET", f"/acp/v1/requests/{req1_id}"),
                ("GET", "/acp/v1/events"),
                ("GET", "/acp/v1/notifications"),
                ("GET", f"/acp/v1/block-reactions/{rx1['id']}"),
                ("GET", f"/acp/v1/block-reaction-bindings/{b2['id']}/reactions"),
                ("GET", f"/acp/v1/block-reaction-bindings/{b2['id']}/reactions/{rx2['id']}/context"),
            ):
                status, _ = self.http_call(b1_token, method, path)
                assert status == 401, f"binding1 token unexpectedly got {status} on {method} {path}"
            status, _ = self.http_call(self.owner_token(), "GET", f"/acp/v1/block-reaction-bindings/{b1['id']}/reactions")
            assert status == 401, f"owner token unexpectedly got {status} on scoped reactions"
            # CLI agent refuses owner token file!
            _, agent_err = self.run_cli(
                "block-reactions", "agent",
                "--endpoint", self.proxy.endpoint,
                "--binding", b1["id"],
                "--binding-token-file", str(self.token),
                env=self.external_agent_env,
                expect_rc=1,
                parse_json=False,
            )
            assert "invalid format" in agent_err, agent_err

            # 5. Daemon SIGKILL during analyzing -> unknown (daemon_restart) -> no blind retry -> explicit owner resolve!
            b3_token_file = self.root / "private/binding-recovery.token"
            b3_cursor_file = self.root / "private/binding-recovery.cursor.json"
            b3, _ = self.owner_cli(
                "block-reactions", "bind",
                "--request", req1_id,
                "--recipient", "recovery-triage",
                "--binding-token-file", str(b3_token_file),
            )
            b3_token = b3_token_file.read_text(encoding="utf-8").strip()
            # Late binding immediately materialized the active work_blocked on req1!
            st_l, r3_page = self.http_call(b3_token, "GET", f"/acp/v1/block-reaction-bindings/{b3['id']}/reactions?active_only=true")
            assert st_l == 200 and len(r3_page["reactions"]) == 1, (st_l, r3_page)
            rx3 = r3_page["reactions"][0]
            st_a, acked3 = self.http_call(b3_token, "POST", f"/acp/v1/block-reaction-bindings/{b3['id']}/reactions/{rx3['id']}/ack",
                                          {"expected_version": rx3["version"], "handler_id": "crash-test"}, str(uuid.uuid4()))
            assert st_a == 200, (st_a, acked3)
            st_s, started3 = self.http_call(b3_token, "POST", f"/acp/v1/block-reaction-bindings/{b3['id']}/reactions/{rx3['id']}/start",
                                            {"expected_version": acked3["version"], "handler_id": "crash-test"}, str(uuid.uuid4()))
            assert st_s == 200 and started3["reaction"]["state"] == "analyzing", (st_s, started3)

            # SIGKILL arteld while rx3 is analyzing, then restart on same SQLite DB.
            self.stop_daemon(sigkill=True)
            self.start_daemon(configured=True)
            show3_unknown, _ = self.owner_cli("block-reactions", "show", "--reaction", rx3["id"])
            assert show3_unknown["reaction"]["state"] == "unknown", show3_unknown
            assert show3_unknown["reaction"]["unknown_reason"] == "daemon_restart", show3_unknown
            assert show3_unknown["recovery"] is not None, show3_unknown

            # Start headless agent on b3: MUST NOT auto-retry unknown, MUST emit recovery_required.
            agent3 = self.start_headless_agent(b3["id"], b3_token_file, b3_cursor_file, "recovery-agent")
            wait_until(
                lambda: any(e.get("type") == "recovery_required" and e.get("reaction_id") == rx3["id"] for e in agent3.events()),
                timeout=10.0,
                message="agent3 did not emit recovery_required for daemon_restart unknown",
            )
            time.sleep(0.4)
            still_unknown, _ = self.owner_cli("block-reactions", "show", "--reaction", rx3["id"])
            assert still_unknown["reaction"]["state"] == "unknown" and still_unknown["reaction"]["attempt_count"] == 1, still_unknown

            # Explicit owner resolve -> received -> agent3 executes attempt 2 -> recommended!
            resolved3, _ = self.owner_cli(
                "block-reactions", "resolve",
                "--reaction", rx3["id"],
                "--action", "received",
                "--expected-version", str(still_unknown["reaction"]["version"]),
            )
            assert resolved3["state"] == "received", resolved3
            wait_until(
                lambda: self.owner_cli("block-reactions", "show", "--reaction", rx3["id"])[0]["reaction"]["state"] == "recommended",
                timeout=10.0,
                message="agent3 did not complete analysis after owner resolve --action received",
            )
            done3, _ = self.owner_cli("block-reactions", "show", "--reaction", rx3["id"])
            assert done3["reaction"]["attempt_count"] == 2, done3
            assert done3["reaction"]["recommendation"]["classification"] == "review_round_limit_failed", done3

            # Also verify revoke + rebind dedupe + resolve unknown -> received -> replacement_reaction_id!
            b4_token_file = self.root / "private/binding-fence.token"
            b4, _ = self.owner_cli("block-reactions", "bind", "--request", req1_id, "--recipient", "fence-triage", "--binding-token-file", str(b4_token_file))
            b4_token = b4_token_file.read_text(encoding="utf-8").strip()
            _, r4_page = self.http_call(b4_token, "GET", f"/acp/v1/block-reaction-bindings/{b4['id']}/reactions?active_only=true")
            rx4 = r4_page["reactions"][0]
            _, a4 = self.http_call(b4_token, "POST", f"/acp/v1/block-reaction-bindings/{b4['id']}/reactions/{rx4['id']}/ack",
                                   {"expected_version": rx4["version"]}, str(uuid.uuid4()))
            _, s4 = self.http_call(b4_token, "POST", f"/acp/v1/block-reaction-bindings/{b4['id']}/reactions/{rx4['id']}/start",
                                   {"expected_version": a4["version"]}, str(uuid.uuid4()))
            # Revoke b4 while rx4 is analyzing, fence to unknown, then rebind same recipient_id -> must NOT auto-duplicate!
            self.owner_cli("block-reactions", "revoke", "--binding", b4["id"], "--expected-version", str(b4["version"]))
            fenced4, _ = self.owner_cli("block-reactions", "resolve", "--reaction", rx4["id"], "--action", "unknown", "--expected-version", str(s4["reaction"]["version"] + 1))
            assert fenced4["state"] == "unknown" and fenced4["superseded_reason"] == "binding_revoked", fenced4
            b4_new_token_file = self.root / "private/binding-fence-v2.token"
            b4_new_cursor_file = self.root / "private/binding-fence-v2.cursor.json"
            b4_new, _ = self.owner_cli("block-reactions", "bind", "--request", req1_id, "--recipient", "fence-triage", "--binding-token-file", str(b4_new_token_file))
            b4_new_token = b4_new_token_file.read_text(encoding="utf-8").strip()
            _, r4_new_before = self.http_call(b4_new_token, "GET", f"/acp/v1/block-reaction-bindings/{b4_new['id']}/reactions?active_only=true")
            assert len(r4_new_before["reactions"]) == 0, r4_new_before
            # Explicit resolve unknown -> received supersedes old reaction with replacement_reaction_id and creates 1 fresh pending on b4_new!
            migrated4, _ = self.owner_cli("block-reactions", "resolve", "--reaction", rx4["id"], "--action", "received", "--expected-version", str(fenced4["version"]))
            assert migrated4["state"] == "superseded" and migrated4["replacement_reaction_id"], migrated4
            rep_id = migrated4["replacement_reaction_id"]
            agent4 = self.start_headless_agent(b4_new["id"], b4_new_token_file, b4_new_cursor_file, "rebound-agent")
            wait_until(
                lambda: self.owner_cli("block-reactions", "show", "--reaction", rep_id)[0]["reaction"]["state"] == "recommended",
                timeout=10.0,
                message="replacement reaction on rebound binding did not reach recommended",
            )
            agent4.stop(check_rc=True)

            # 6. Cleared block -> superseded with zero analysis attempts!
            req3, _ = self.owner_cli("requests", "create", "--project", acp_proj["id"], "--goal", "CLEARED_BLOCK_SCENARIO")
            req3_id = req3["id"]
            b5_token_file = self.root / "private/binding-cleared.token"
            b5_cursor_file = self.root / "private/binding-cleared.cursor.json"
            b5, _ = self.owner_cli("block-reactions", "bind", "--request", req3_id, "--recipient", "cleared-triage", "--binding-token-file", str(b5_token_file))

            def wait_req3_pending_reaction():
                page, _ = self.owner_cli("block-reactions", "list", "--request", req3_id)
                return page["reactions"][0] if page["reactions"] else None

            rx5 = wait_until(wait_req3_pending_reaction, timeout=15.0, message="req3 did not produce work_blocked reaction")
            assert rx5["state"] == "pending" and rx5["attempt_count"] == 0, rx5
            # Clear the block by waking the stalled developer before any agent starts!
            self.owner_cli("requests", "message", "--request", req3_id, "--recipient", rx5["participant"], "--text", "Continue and finish card")
            wait_until(
                lambda: self.owner_cli("block-reactions", "show", "--reaction", rx5["id"])[0]["reaction"]["state"] == "superseded",
                timeout=15.0,
                message="cleared block reaction did not become superseded",
            )
            # Start an agent after block cleared: MUST perform zero analysis attempts!
            agent5 = self.start_headless_agent(b5["id"], b5_token_file, b5_cursor_file, "cleared-agent")
            time.sleep(0.4)
            rx5_after, _ = self.owner_cli("block-reactions", "show", "--reaction", rx5["id"])
            assert rx5_after["reaction"]["state"] == "superseded" and rx5_after["reaction"]["attempt_count"] == 0, rx5_after
            agent5.stop(check_rc=True)

            # 7. Binding revocation immediately terminates live headless agent with 401 while keeping saved recommendation readable!
            revoked1, _ = self.owner_cli("block-reactions", "revoke", "--binding", b1["id"], "--expected-version", str(b1["version"]))
            assert revoked1["status"] == "revoked", revoked1
            rc1 = agent1.wait_exit(timeout=10.0)
            assert rc1 == 1 and "rejected or revoked" in agent1.stderr_text(), (rc1, agent1.stderr_text())
            # Owner can still read already-saved recommendation after binding revocation.
            after_revoke_show, _ = self.owner_cli("block-reactions", "show", "--reaction", rx1["id"])
            assert after_revoke_show["reaction"]["state"] == "recommended", after_revoke_show
            assert after_revoke_show["reaction"]["recommendation"]["classification"] == "review_round_limit_failed"

            agent2.stop(check_rc=True)
            agent3.stop(check_rc=True)
            assert self.http_call(b1_token, "PUT", f"/acp/v1/requests/{req1_id}/close-external", {}, str(uuid.uuid4()))[0] == 401
            self.close_externally_completed_review_request(req1_id, rev_proj["id"], reviews1)
            print("block_reactions_acceptance: PASS")
        finally:
            for proc in self.active_agents:
                proc.stop(check_rc=False)
            self.stop_daemon(sigkill=True)
            if self.proxy is not None:
                self.proxy.close()


def main():
    with tempfile.TemporaryDirectory(prefix="artel-block-reactions-e2e-") as tmp:
        BlockReactionsAcceptance(Path(tmp)).run()


if __name__ == "__main__":
    main()
