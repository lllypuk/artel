"""Isolated E2E acceptance for Epic 4b: post-turn initiator callback receiver and Codex App Server adapter."""
import base64
import hashlib
import http.client
import json
import os
from pathlib import Path
import queue
import re
import select
import signal
import socket
import struct
import subprocess
import sys
import tempfile
import threading
import time
import uuid

ROOT = Path(__file__).resolve().parents[2]
BIN = ROOT / "build/bin"
WS_GUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"


class FakeCodexAppServer:
    """Isolated local Unix WebSocket JSON-RPC fake simulating Codex App Server 0.177.4."""

    def __init__(self, socket_path: Path, thread_id: str):
        self.socket_path = socket_path
        self.thread_id = thread_id
        self._lock = threading.Lock()
        self._mode = "normal"  # normal | non_ws | unsupported_read | drop_after_turn_start | delay_turn_start
        self._thread_status = "idle"
        self._delay_event = threading.Event()
        self.turn_started_event = threading.Event()
        self.methods = []
        self.resume_params = []
        self.turn_params = []
        self.raw_frames = []
        self.dialogue_replies = []
        self._sock = None
        self._thread = None
        self._running = False

    def set_state(self, mode=None, thread_status=None):
        with self._lock:
            if mode is not None:
                self._mode = mode
            if thread_status is not None:
                self._thread_status = thread_status

    def release_delay(self):
        self._delay_event.set()

    def reset_delay(self):
        self._delay_event.clear()
        self.turn_started_event.clear()

    def start(self):
        with self._lock:
            if self._running:
                return
            if self.socket_path.exists():
                self.socket_path.unlink()
            sock = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
            sock.bind(str(self.socket_path))
            os.chmod(self.socket_path, 0o600)
            sock.listen(32)
            sock.settimeout(0.1)
            self._sock = sock
            self._running = True
            self._thread = threading.Thread(target=self._accept_loop, daemon=True)
            self._thread.start()

    def stop(self):
        with self._lock:
            self._running = False
            sock = self._sock
            self._sock = None
            t = self._thread
            self._thread = None
        self._delay_event.set()
        if sock is not None:
            try:
                sock.close()
            except OSError:
                pass
        if t is not None:
            t.join(timeout=2)
        if self.socket_path.exists():
            try:
                self.socket_path.unlink()
            except OSError:
                pass

    def _accept_loop(self):
        while True:
            with self._lock:
                if not self._running or self._sock is None:
                    return
                sock = self._sock
            try:
                conn, _ = sock.accept()
            except socket.timeout:
                continue
            except OSError:
                return
            threading.Thread(target=self._handle_conn, args=(conn,), daemon=True).start()

    def _handle_conn(self, conn: socket.socket):
        try:
            conn.settimeout(10)
            buf = b""
            while b"\r\n\r\n" not in buf:
                chunk = conn.recv(4096)
                if not chunk:
                    return
                buf += chunk
            header_text = buf.split(b"\r\n\r\n", 1)[0].decode("latin1")
            with self._lock:
                mode = self._mode
            if mode == "non_ws":
                conn.sendall(b"HTTP/1.1 404 Not Found\r\nContent-Length: 0\r\n\r\n")
                return
            key = ""
            for line in header_text.splitlines()[1:]:
                if ":" in line:
                    k, v = line.split(":", 1)
                    if k.strip().lower() == "sec-websocket-key":
                        key = v.strip()
            accept = base64.b64encode(hashlib.sha1((key + WS_GUID).encode("ascii")).digest()).decode("ascii")
            conn.sendall(
                (
                    "HTTP/1.1 101 Switching Protocols\r\n"
                    "Upgrade: websocket\r\n"
                    "Connection: Upgrade\r\n"
                    f"Sec-WebSocket-Accept: {accept}\r\n\r\n"
                ).encode("ascii")
            )
            reader = conn.makefile("rb")
            while True:
                op, payload = _read_ws_frame(reader)
                if op is None or op == 0x8:
                    return
                if op == 0x9:
                    _write_ws_frame(conn, 0xA, payload)
                    continue
                if op != 0x1:
                    continue
                text = payload.decode("utf-8")
                with self._lock:
                    self.raw_frames.append(text)
                msg = json.loads(text)
                method = msg.get("method", "")
                rpc_id = msg.get("id")
                params = msg.get("params") or {}
                with self._lock:
                    self.methods.append(method)
                    mode = self._mode
                    status = self._thread_status
                if rpc_id is None:
                    continue
                if not self._reply(conn, rpc_id, method, params, mode, status):
                    return
        except OSError:
            return
        finally:
            try:
                conn.close()
            except OSError:
                pass

    def _reply(self, conn, rpc_id, method, params, mode, status):
        def send_result(res):
            raw = json.dumps({"jsonrpc": "2.0", "id": rpc_id, "result": res}).encode("utf-8")
            _write_ws_frame(conn, 0x1, raw)
            return True

        def send_err(code, message):
            raw = json.dumps({"jsonrpc": "2.0", "id": rpc_id, "error": {"code": code, "message": message}}).encode("utf-8")
            _write_ws_frame(conn, 0x1, raw)
            return True

        if method == "initialize":
            return send_result({"userAgent": "codex-fake/0.177.4"})
        if method == "thread/read":
            if mode == "unsupported_read":
                return send_err(-32601, "Method not found")
            if params.get("threadId") != self.thread_id:
                return send_err(-32004, "thread not found")
            return send_result({"thread": {"id": self.thread_id, "status": {"type": status}}})
        if method == "thread/resume":
            with self._lock:
                self.resume_params.append(params)
            return send_result({"thread": {"id": self.thread_id}})
        if method == "turn/start":
            with self._lock:
                self.turn_params.append(params)
                idx = len(self.turn_params)
            self.turn_started_event.set()
            if mode == "drop_after_turn_start":
                return False
            if mode == "delay_turn_start":
                self._delay_event.wait(timeout=10)
                return False
            return send_result({"turn": {"id": f"fake-turn-{idx}"}})
        return send_err(-32601, "Method not found")


def _read_exact(reader, n):
    data = reader.read(n)
    if not data or len(data) < n:
        return None
    return data


def _read_ws_frame(reader):
    hdr = _read_exact(reader, 2)
    if hdr is None:
        return None, b""
    op = hdr[0] & 0x0F
    masked = (hdr[1] & 0x80) != 0
    length = hdr[1] & 0x7F
    if length == 126:
        ext = _read_exact(reader, 2)
        if ext is None:
            return None, b""
        length = struct.unpack("!H", ext)[0]
    elif length == 127:
        ext = _read_exact(reader, 8)
        if ext is None:
            return None, b""
        length = struct.unpack("!Q", ext)[0]
    mask = _read_exact(reader, 4) if masked else b""
    if masked and mask is None:
        return None, b""
    payload = _read_exact(reader, length) if length else b""
    if length and payload is None:
        return None, b""
    if masked and payload:
        payload = bytes(b ^ mask[i % 4] for i, b in enumerate(payload))
    return op, payload


def _write_ws_frame(conn, op, payload):
    n = len(payload)
    if n <= 125:
        hdr = bytes([0x80 | op, n])
    elif n <= 65535:
        hdr = struct.pack("!BBH", 0x80 | op, 126, n)
    else:
        hdr = struct.pack("!BBQ", 0x80 | op, 127, n)
    conn.sendall(hdr + payload)


class SimpleSSEProxy:
    """Loopback TCP/HTTP proxy supporting mid-stream SSE drops and duplicate frame injection."""

    def __init__(self, upstream_host, upstream_port):
        self._lock = threading.Lock()
        self._upstream = (upstream_host, upstream_port)
        self._stream_conns = []
        self._dup_frames = []
        self._active = set()
        self._closed = False
        self._sock = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
        self._sock.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
        self._sock.bind(("127.0.0.1", 0))
        self._sock.listen(64)
        self._sock.settimeout(0.1)
        self.port = self._sock.getsockname()[1]
        self.endpoint = f"http://127.0.0.1:{self.port}"
        self._thread = threading.Thread(target=self._loop, daemon=True)
        self._thread.start()

    def set_upstream(self, host, port):
        with self._lock:
            self._upstream = (host, port)

    def drop_streams(self):
        with self._lock:
            conns = list(self._stream_conns)
            self._stream_conns.clear()
        for c, u in conns:
            for s in (c, u):
                try:
                    s.shutdown(socket.SHUT_RDWR)
                except OSError:
                    pass
                try:
                    s.close()
                except OSError:
                    pass

    def close(self):
        with self._lock:
            self._closed = True
            socks = list(self._active)
            self._active.clear()
            self._stream_conns.clear()
        try:
            self._sock.close()
        except OSError:
            pass
        for s in socks:
            try:
                s.close()
            except OSError:
                pass
        self._thread.join(timeout=2)

    def _loop(self):
        while True:
            with self._lock:
                if self._closed:
                    return
            try:
                client, _ = self._sock.accept()
            except socket.timeout:
                continue
            except OSError:
                return
            threading.Thread(target=self._bridge, args=(client,), daemon=True).start()

    def _bridge(self, client: socket.socket):
        with self._lock:
            if self._closed:
                client.close()
                return
            self._active.add(client)
            host, port = self._upstream
        upstream = None
        try:
            upstream = socket.create_connection((host, port), timeout=5)
            with self._lock:
                self._active.add(upstream)
            # Read full HTTP request headers so we can rewrite Host to upstream port and detect SSE stream.
            buf = b""
            while b"\r\n\r\n" not in buf:
                chunk = client.recv(8192)
                if not chunk:
                    return
                buf += chunk
            head_raw, rest = buf.split(b"\r\n\r\n", 1)
            lines = head_raw.split(b"\r\n")
            is_stream = b"/acp/v1/stream" in lines[0]
            rewritten = [lines[0]]
            for ln in lines[1:]:
                low = ln.lower()
                if low.startswith(b"host:"):
                    rewritten.append(f"Host: {host}:{port}".encode("ascii"))
                elif low.startswith(b"connection:"):
                    continue
                else:
                    rewritten.append(ln)
            rewritten.append(b"Connection: close")
            upstream.sendall(b"\r\n".join(rewritten) + b"\r\n\r\n" + rest)
            if is_stream:
                with self._lock:
                    self._stream_conns.append((client, upstream))
            t1 = threading.Thread(target=self._pipe, args=(client, upstream), daemon=True)
            t2 = threading.Thread(target=self._pipe, args=(upstream, client), daemon=True)
            t1.start()
            t2.start()
            t1.join()
            t2.join()
        except OSError:
            pass
        finally:
            with self._lock:
                self._active.discard(client)
                if upstream is not None:
                    self._active.discard(upstream)
            for s in (client, upstream):
                if s is not None:
                    try:
                        s.close()
                    except OSError:
                        pass

    @staticmethod
    def _pipe(src, dst):
        try:
            while True:
                data = src.recv(8192)
                if not data:
                    try:
                        dst.shutdown(socket.SHUT_WR)
                    except OSError:
                        pass
                    return
                dst.sendall(data)
        except OSError:
            return


def run_cli(env, args, expect_rc=0):
    proc = subprocess.run(
        [str(BIN / "artelctl"), *args],
        env=env,
        capture_output=True,
        text=True,
        timeout=20,
    )
    if proc.returncode != expect_rc:
        raise AssertionError(
            f"artelctl {args} exited {proc.returncode}, want {expect_rc}\nstdout={proc.stdout}\nstderr={proc.stderr}"
        )
    return proc


def start_daemon(env, data_dir, token_file, acp_config=None):
    cmd = [
        str(BIN / "arteld"),
        "--data-dir",
        str(data_dir),
        "--token-file",
        str(token_file),
        "--listen",
        "127.0.0.1:0",
    ]
    if acp_config is not None:
        cmd.extend(["--acp-config", str(acp_config)])
    proc = subprocess.Popen(cmd, env=env, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
    r, _, _ = select.select([proc.stdout], [], [], 15)
    if not r:
        proc.kill()
        raise AssertionError("arteld startup timed out")
    line = proc.stdout.readline().strip()
    m = re.match(r"^arteld: listening 127\.0\.0\.1:(\d+)$", line)
    if not m:
        proc.kill()
        raise AssertionError(f"unexpected arteld line: {line!r} stderr={proc.stderr.read()!r}")
    return proc, int(m.group(1))


def stop_proc(proc, sig=signal.SIGTERM):
    if proc is None or proc.poll() is not None:
        return
    proc.send_signal(sig)
    try:
        proc.communicate(timeout=10)
    except subprocess.TimeoutExpired:
        proc.kill()
        proc.communicate(timeout=5)


def init_git_repo(repo_dir: Path, env):
    repo_dir.mkdir(parents=True, mode=0o700)
    subprocess.run(["git", "init", "-q"], cwd=repo_dir, env=env, check=True)
    subprocess.run(["git", "config", "user.email", "pilot@example.local"], cwd=repo_dir, env=env, check=True)
    subprocess.run(["git", "config", "user.name", "Pilot"], cwd=repo_dir, env=env, check=True)
    (repo_dir / "README.md").write_text("pilot base\n")
    subprocess.run(["git", "add", "README.md"], cwd=repo_dir, env=env, check=True)
    subprocess.run(["git", "commit", "-q", "-m", "base"], cwd=repo_dir, env=env, check=True)


def write_grant(path: Path, grant_json: dict):
    path.write_text(json.dumps(grant_json))
    os.chmod(path, 0o600)


class ReceiverRunner:
    def __init__(self, env, args):
        self.events = queue.Queue()
        self.all_lines = []
        self.proc = subprocess.Popen(
            [str(BIN / "artelctl"), *args],
            env=env,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
        )
        self._thread = threading.Thread(target=self._read_loop, daemon=True)
        self._thread.start()

    def _read_loop(self):
        for line in self.proc.stdout:
            s = line.strip()
            if not s:
                continue
            self.all_lines.append(s)
            self.events.put(json.loads(s))

    def wait_for(self, predicate, timeout=10.0):
        deadline = time.monotonic() + timeout
        seen = []
        while time.monotonic() < deadline:
            rem = max(0.05, deadline - time.monotonic())
            try:
                ev = self.events.get(timeout=min(0.2, rem))
                seen.append(ev)
                if predicate(ev):
                    return ev
            except queue.Empty:
                if self.proc.poll() is not None:
                    break
        raise AssertionError(f"timed out waiting for receiver event; seen={seen} stderr={self.proc.stderr.read() if self.proc.poll() is not None else ''}")

    def stop(self):
        stop_proc(self.proc, signal.SIGTERM)
        self._thread.join(timeout=3)


def main():
    with tempfile.TemporaryDirectory(prefix="artel-cb-e2e-") as tmp:
        root = Path(tmp)
        os.chmod(root, 0o700)
        home = root / "home"
        home.mkdir(mode=0o700)
        priv = root / "private"
        priv.mkdir(mode=0o700)
        data_dir = root / "data"
        token_file = priv / "owner.token"
        repo_dir = root / "repo"

        env = {k: v for k, v in os.environ.items() if not k.startswith("ARTEL_")}
        env["HOME"] = str(home)
        env["XDG_CONFIG_HOME"] = str(home / "config")
        env["XDG_DATA_HOME"] = str(home / "data")
        init_git_repo(repo_dir, env)

        # Tiny failing fake ACP adapter to trigger a real work_blocked event cleanly.
        fail_acp = priv / "fail-acp.py"
        fail_acp.write_text("#!/usr/bin/env python3\nimport sys\nsys.exit(1)\n")
        os.chmod(fail_acp, 0o700)
        coord_home = priv / "coord-home"
        dev_home = priv / "dev-home"
        coord_home.mkdir(mode=0o700)
        dev_home.mkdir(mode=0o700)

        daemon, port = start_daemon(env, data_dir, token_file)
        proxy = SimpleSSEProxy("127.0.0.1", port)
        thread_id = str(uuid.uuid4())
        codex_sock = priv / "codex.sock"
        fake_codex = FakeCodexAppServer(codex_sock, thread_id)
        receiver = None
        try:
            endpoint = proxy.endpoint
            owner_flags = ["--endpoint", endpoint, "--token-file", str(token_file)]

            # Register project & create request 1.
            proj = json.loads(
                run_cli(env, ["projects", "register", *owner_flags, "--name", "CB Pilot", "--root", str(repo_dir)]).stdout
            )
            req1 = json.loads(
                run_cli(
                    env,
                    [
                        "requests",
                        "create",
                        *owner_flags,
                        "--project",
                        proj["id"],
                        "--goal",
                        "SECRET_GOAL_CANARY_E2E",
                    ],
                ).stdout
            )
            req1_id = req1["id"]
            coord1_file = priv / "coord1.grant"
            run_cli(
                env,
                [
                    "requests",
                    "credential",
                    *owner_flags,
                    "--request",
                    req1_id,
                    "--participant",
                    "coordinator",
                    "--output",
                    str(coord1_file),
                ],
            )
            coord1_grant = json.loads(coord1_file.read_text())
            run_cli(env, ["requests", "start", "--endpoint", endpoint, "--agent-file", str(coord1_file)])

            # Verify agent grant is rejected by callbacks CLI (--agent-file exit 2) and API (HTTP 401).
            run_cli(env, ["callbacks", "list", "--endpoint", endpoint, "--agent-file", str(coord1_file)], expect_rc=2)
            conn = http.client.HTTPConnection("127.0.0.1", proxy.port, timeout=5)
            conn.request("GET", "/acp/v1/callbacks", headers={"Authorization": "Bearer " + coord1_grant["token"]})
            assert conn.getresponse().status == 401
            conn.close()

            # Scenario 1: Explicit client support check diagnostics at connect time.
            res_ag = run_cli(env, ["callbacks", "check", "--client", "agterm", "--conversation", thread_id], expect_rc=3)
            rep_ag = json.loads(res_ag.stdout)
            assert not rep_ag["supported"] and rep_ag["reason"] == "unsupported_client", rep_ag

            fake_codex.set_state(mode="non_ws")
            fake_codex.start()
            res_nws = run_cli(
                env,
                ["callbacks", "check", "--client", "codex", "--codex-socket", str(codex_sock), "--conversation", thread_id],
                expect_rc=3,
            )
            assert json.loads(res_nws.stdout)["reason"] == "unsupported_client"

            # Explicit bind to codex conversation + separate passive agterm notification binding (untouched!).
            run_cli(env, ["callbacks", "bind", *owner_flags, "--request", req1_id, "--client", "codex", "--conversation", thread_id])
            agterm_session = str(uuid.uuid4())
            agterm_bind = json.loads(
                run_cli(
                    env,
                    ["notifications", "bind", *owner_flags, "--request", req1_id, "--client", "agterm", "--session", agterm_session],
                ).stdout
            )
            assert agterm_bind["delivery_mode"] == "notify_only"

            # Unsupported thread/read fails both check (exit 3) and receive (exit 3, zero dispatches).
            fake_codex.set_state(mode="unsupported_read")
            res_unsup = run_cli(
                env,
                ["callbacks", "check", *owner_flags, "--request", req1_id, "--client", "codex", "--codex-socket", str(codex_sock)],
                expect_rc=3,
            )
            assert json.loads(res_unsup.stdout)["reason"] == "unsupported_client"

            cursor1 = priv / "cb1.cursor.json"
            rec_bad = run_cli(
                env,
                [
                    "callbacks",
                    "receive",
                    *owner_flags,
                    "--request",
                    req1_id,
                    "--client",
                    "codex",
                    "--codex-socket",
                    str(codex_sock),
                    "--cursor-file",
                    str(cursor1),
                    "--retry-interval",
                    "100ms",
                ],
                expect_rc=3,
            )
            assert "client_unsupported" in rec_bad.stdout
            assert len(fake_codex.turn_params) == 0

            # Scenario 2: Active turn -> turn ends -> decision_requested -> one concise Russian reply + dedup.
            fake_codex.set_state(mode="normal", thread_status="active")
            res_ok = run_cli(
                env,
                ["callbacks", "check", *owner_flags, "--request", req1_id, "--client", "codex", "--codex-socket", str(codex_sock)],
                expect_rc=0,
            )
            rep_ok = json.loads(res_ok.stdout)
            assert rep_ok["supported"] and rep_ok["target_state"] == "active", rep_ok

            receiver = ReceiverRunner(
                env,
                [
                    "callbacks",
                    "receive",
                    *owner_flags,
                    "--request",
                    req1_id,
                    "--client",
                    "codex",
                    "--codex-socket",
                    str(codex_sock),
                    "--cursor-file",
                    str(cursor1),
                    "--retry-interval",
                    "150ms",
                ],
            )
            receiver.wait_for(lambda e: e.get("type") == "stream_connected")

            dec = json.loads(
                run_cli(
                    env,
                    [
                        "requests",
                        "ask",
                        "--endpoint",
                        endpoint,
                        "--agent-file",
                        str(coord1_file),
                        "--question",
                        "SECRET_QUESTION_E2E: выбрать формат?",
                        "--scope",
                        "SECRET_SCOPE_E2E",
                        "--option",
                        "SECRET_OPT_JSON",
                        "--option",
                        "SECRET_OPT_TEXT",
                        "--recommendation",
                        "SECRET_OPT_JSON",
                    ],
                ).stdout
            )
            # While initiator turn is active, receiver sees session_busy and makes ZERO turn/start calls.
            receiver.wait_for(lambda e: e.get("type") == "retryable_failure" and e.get("failure_reason") == "session_busy")
            assert len(fake_codex.turn_params) == 0 and len(fake_codex.resume_params) == 0

            # Initiator turn finishes -> thread becomes idle -> receiver resumes and dispatches ONCE.
            fake_codex.set_state(thread_status="idle")
            acc_ev = receiver.wait_for(lambda e: e.get("type") == "accepted")
            cb1_id = acc_ev["callback_id"]
            assert len(fake_codex.resume_params) == 1 and fake_codex.resume_params[0] == {
                "threadId": thread_id,
                "excludeTurns": True,
            }
            assert len(fake_codex.turn_params) == 1 and set(fake_codex.turn_params[0].keys()) == {"threadId", "input"}

            # Verify zero canary/secret/path leakage in WebSocket frames and receiver NDJSON.
            owner_secret = token_file.read_text().strip()
            all_wire = "\n".join(fake_codex.raw_frames + receiver.all_lines)
            for canary in (
                owner_secret,
                "SECRET_GOAL_CANARY_E2E",
                "SECRET_QUESTION_E2E",
                "SECRET_SCOPE_E2E",
                "SECRET_OPT_JSON",
                "SECRET_OPT_TEXT",
                str(priv),
            ):
                assert canary not in all_wire, f"canary leaked: {canary}"

            # Verify accepted alone does NOT prove processing or reply.
            show_acc = json.loads(run_cli(env, ["callbacks", "show", *owner_flags, "--callback", cb1_id]).stdout)
            assert show_acc["callback"]["state"] == "accepted"
            assert show_acc["callback"]["accepted_at"] is not None
            assert show_acc["callback"]["processing_confirmed_at"] is None
            assert show_acc["callback"]["replied_at"] is None

            # Fake initiator wakes up in the dialogue: reads authorized details, acks, posts concise Russian reply, confirms reply.
            details1 = json.loads(run_cli(env, ["callbacks", "details", *owner_flags, "--callback", cb1_id]).stdout)
            assert details1["decision"]["id"] == dec["id"]
            assert details1["decision"]["recommendation"] == "SECRET_OPT_JSON"

            ack_key = str(uuid.uuid4())
            ack_v = str(show_acc["callback"]["version"])
            proc_cb = json.loads(
                run_cli(env, ["callbacks", "ack", *owner_flags, "--callback", cb1_id, "--expected-version", ack_v, "--request-id", ack_key]).stdout
            )
            assert proc_cb["state"] == "processing" and proc_cb["processing_confirmed_at"] is not None and proc_cb["replied_at"] is None
            # Lost ack confirmation replay with same request-id returns exact committed state.
            proc_replay = json.loads(
                run_cli(env, ["callbacks", "ack", *owner_flags, "--callback", cb1_id, "--expected-version", ack_v, "--request-id", ack_key]).stdout
            )
            assert proc_replay["version"] == proc_cb["version"]

            # Initiator posts ONE concise Russian reply with recommendation into original dialogue.
            fake_codex.dialogue_replies.append(
                f"Требуется решение по запросу {req1_id}: выбрать формат? Варианты: SECRET_OPT_JSON, SECRET_OPT_TEXT. Рекомендация: SECRET_OPT_JSON."
            )
            rep_key = str(uuid.uuid4())
            rep_v = str(proc_cb["version"])
            replied_cb = json.loads(
                run_cli(env, ["callbacks", "confirm-reply", *owner_flags, "--callback", cb1_id, "--expected-version", rep_v, "--request-id", rep_key]).stdout
            )
            assert replied_cb["state"] == "replied" and replied_cb["replied_at"] is not None
            # Lost confirm-reply replay succeeds; duplicate with new key fails (409).
            rep_replay = json.loads(
                run_cli(env, ["callbacks", "confirm-reply", *owner_flags, "--callback", cb1_id, "--expected-version", rep_v, "--request-id", rep_key]).stdout
            )
            assert rep_replay["version"] == replied_cb["version"]
            run_cli(
                env,
                ["callbacks", "confirm-reply", *owner_flags, "--callback", cb1_id, "--expected-version", str(replied_cb["version"])],
                expect_rc=1,
            )

            show_rep = json.loads(run_cli(env, ["callbacks", "show", *owner_flags, "--callback", cb1_id]).stdout)
            for k in (
                "event_to_saved_ms",
                "event_to_accepted_ms",
                "event_to_processing_ms",
                "event_to_replied_ms",
                "accepted_to_processing_ms",
                "processing_to_replied_ms",
                "accepted_to_replied_ms",
            ):
                assert show_rep["timing"][k] is not None and show_rep["timing"][k] >= 0, show_rep["timing"]

            # Drop SSE stream and restart receiver -> ZERO duplicate dispatches!
            proxy.drop_streams()
            receiver.stop()
            receiver = ReceiverRunner(
                env,
                [
                    "callbacks",
                    "receive",
                    *owner_flags,
                    "--request",
                    req1_id,
                    "--client",
                    "codex",
                    "--codex-socket",
                    str(codex_sock),
                    "--cursor-file",
                    str(cursor1),
                    "--retry-interval",
                    "150ms",
                ],
            )
            receiver.wait_for(lambda e: e.get("type") == "stream_connected")
            time.sleep(0.3)
            assert len(fake_codex.turn_params) == 1 and len(fake_codex.dialogue_replies) == 1

            # Owner answers decision; close request 1 after simulating client disconnect + reconnect!
            run_cli(env, ["requests", "answer", *owner_flags, "--request", req1_id, "--decision", dec["id"], "--choice", "SECRET_OPT_JSON"])

            # Scenario 3: Client closed/disconnected during request_completed -> event saved -> client reconnects -> delivered!
            fake_codex.stop()
            card1 = json.loads(
                run_cli(env, ["requests", "add-card", "--endpoint", endpoint, "--agent-file", str(coord1_file), "--title", "C1"]).stdout
            )
            dev1_file = priv / "dev1.grant"
            run_cli(
                env,
                [
                    "requests",
                    "credential",
                    *owner_flags,
                    "--request",
                    req1_id,
                    "--participant",
                    card1["id"],
                    "--output",
                    str(dev1_file),
                ],
            )
            run_cli(env, ["requests", "move", "--endpoint", endpoint, "--agent-file", str(dev1_file), "--card", card1["id"], "--state", "development", "--expected-version", "1"])
            req1_full = json.loads(run_cli(env, ["requests", "show", *owner_flags, "--request", req1_id]).stdout)
            wt = Path(req1_full["workspace"]["path"])
            (wt / "done.txt").write_text("ok\n")
            subprocess.run(["git", "add", "done.txt"], cwd=wt, env=env, check=True)
            subprocess.run(["git", "commit", "-q", "-m", "done"], cwd=wt, env=env, check=True)
            rev1 = subprocess.check_output(["git", "rev-parse", "HEAD"], cwd=wt, env=env, text=True).strip()
            run_cli(env, ["requests", "move", "--endpoint", endpoint, "--agent-file", str(dev1_file), "--card", card1["id"], "--state", "review", "--revision", rev1, "--expected-version", "2"])
            run_cli(env, ["requests", "move", "--endpoint", endpoint, "--agent-file", str(coord1_file), "--card", card1["id"], "--state", "done", "--reason", "ok", "--expected-version", "3"])
            run_cli(
                env,
                [
                    "requests",
                    "close",
                    "--endpoint",
                    endpoint,
                    "--agent-file",
                    str(coord1_file),
                    "--revision",
                    rev1,
                    "--verification",
                    "SECRET_VERIF_E2E",
                    "--summary",
                    "SECRET_SUMMARY_E2E: готово локально",
                ],
            )
            receiver.wait_for(lambda e: e.get("type") == "retryable_failure" and e.get("failure_reason") == "client_unavailable")

            # Client reconnects -> saved completion event delivered once!
            fake_codex.set_state(mode="normal", thread_status="idle")
            fake_codex.start()
            comp_ev = receiver.wait_for(lambda e: e.get("type") == "accepted" and e.get("kind") == "request_completed")
            cb_comp_id = comp_ev["callback_id"]
            assert len(fake_codex.turn_params) == 2

            # Verify callbacks details --format text matches requests result --format text!
            cb_text = run_cli(env, ["callbacks", "details", *owner_flags, "--callback", cb_comp_id, "--format", "text"]).stdout
            res_text = run_cli(env, ["requests", "result", *owner_flags, "--request", req1_id, "--format", "text"]).stdout
            assert cb_text == res_text and "SECRET_SUMMARY_E2E" in cb_text
            assert "SECRET_SUMMARY_E2E" not in "\n".join(fake_codex.raw_frames)
            assert "SECRET_VERIF_E2E" not in "\n".join(fake_codex.raw_frames)

            # Confirm processing and reply for completion.
            comp_show = json.loads(run_cli(env, ["callbacks", "show", *owner_flags, "--callback", cb_comp_id]).stdout)
            comp_proc = json.loads(
                run_cli(env, ["callbacks", "ack", *owner_flags, "--callback", cb_comp_id, "--expected-version", str(comp_show["callback"]["version"])]).stdout
            )
            run_cli(env, ["callbacks", "confirm-reply", *owner_flags, "--callback", cb_comp_id, "--expected-version", str(comp_proc["version"])])
            receiver.stop()
            receiver = None

            # Scenario 4: Unknown outcome on post-turn/start drop + work_blocked via real ACP failure + SIGKILL recovery.
            acp_cfg = priv / "acp.json"
            acp_cfg.write_text(
                json.dumps(
                    {
                        "artelctl": str(BIN / "artelctl"),
                        "turn_timeout_seconds": 30,
                        "projects": {
                            proj["id"]: {
                                "coordinator": {"command": [str(fail_acp)], "home": str(coord_home), "model": "fake"},
                                "developer": {"command": [str(fail_acp)], "home": str(dev_home), "model": "fake"},
                            }
                        },
                    }
                )
            )
            os.chmod(acp_cfg, 0o600)
            stop_proc(daemon, signal.SIGTERM)
            daemon, port = start_daemon(env, data_dir, token_file, acp_config=acp_cfg)
            proxy.set_upstream("127.0.0.1", port)

            req2 = json.loads(
                run_cli(env, ["requests", "create", *owner_flags, "--project", proj["id"], "--goal", "Trigger real ACP work_blocked"]).stdout
            )
            req2_id = req2["id"]
            run_cli(env, ["callbacks", "bind", *owner_flags, "--request", req2_id, "--client", "codex", "--conversation", thread_id])

            # Drop socket immediately after turn/start -> unknown (NO blind retry!).
            fake_codex.set_state(mode="drop_after_turn_start", thread_status="idle")
            cursor2 = priv / "cb2.cursor.json"
            receiver = ReceiverRunner(
                env,
                [
                    "callbacks",
                    "receive",
                    *owner_flags,
                    "--request",
                    req2_id,
                    "--client",
                    "codex",
                    "--codex-socket",
                    str(codex_sock),
                    "--cursor-file",
                    str(cursor2),
                    "--retry-interval",
                    "150ms",
                ],
            )
            unk_ev = receiver.wait_for(lambda e: e.get("type") == "unknown" and e.get("kind") == "work_blocked", timeout=15.0)
            cb_blk_id = unk_ev["callback_id"]
            assert unk_ev["unknown_reason"] == "transport_disconnected"
            turns_before_restart = len(fake_codex.turn_params)
            receiver.stop()

            # Restart receiver -> recovery_required emitted, ZERO blind retry!
            receiver = ReceiverRunner(
                env,
                [
                    "callbacks",
                    "receive",
                    *owner_flags,
                    "--request",
                    req2_id,
                    "--client",
                    "codex",
                    "--codex-socket",
                    str(codex_sock),
                    "--cursor-file",
                    str(cursor2),
                    "--retry-interval",
                    "150ms",
                ],
            )
            receiver.wait_for(lambda e: e.get("type") == "recovery_required" and e.get("callback_id") == cb_blk_id)
            time.sleep(0.3)
            assert len(fake_codex.turn_params) == turns_before_restart
            receiver.stop()
            receiver = None

            # Explicit owner resolve unknown -> pending, then simulate daemon SIGKILL during dispatching!
            blk_show = json.loads(run_cli(env, ["callbacks", "show", *owner_flags, "--callback", cb_blk_id]).stdout)
            run_cli(
                env,
                ["callbacks", "resolve", *owner_flags, "--callback", cb_blk_id, "--action", "pending", "--expected-version", str(blk_show["callback"]["version"])],
            )
            fake_codex.reset_delay()
            fake_codex.set_state(mode="delay_turn_start", thread_status="idle")
            receiver = ReceiverRunner(
                env,
                [
                    "callbacks",
                    "receive",
                    *owner_flags,
                    "--request",
                    req2_id,
                    "--client",
                    "codex",
                    "--codex-socket",
                    str(codex_sock),
                    "--cursor-file",
                    str(cursor2),
                    "--retry-interval",
                    "150ms",
                ],
            )
            assert fake_codex.turn_started_event.wait(timeout=10), "expected delayed turn/start to begin"
            stop_proc(daemon, signal.SIGKILL)
            fake_codex.release_delay()
            receiver.stop()
            receiver = None

            # Restart daemon (without ACP config so no new ACP attempts run) -> RecoverCallbacks sets unknown/daemon_restart!
            daemon, port = start_daemon(env, data_dir, token_file)
            proxy.set_upstream("127.0.0.1", port)
            blk_after_kill = json.loads(run_cli(env, ["callbacks", "show", *owner_flags, "--callback", cb_blk_id]).stdout)
            assert blk_after_kill["callback"]["state"] == "unknown"
            assert blk_after_kill["callback"]["unknown_reason"] == "daemon_restart"

            # Verify passive agterm notification binding remained intact & notify_only.
            ag_after = json.loads(run_cli(env, ["notifications", "binding", *owner_flags, "--request", req1_id]).stdout)
            assert ag_after["client"] == "agterm" and ag_after["delivery_mode"] == "notify_only"

            print("callbacks_acceptance: PASS")
        finally:
            if receiver is not None:
                receiver.stop()
            fake_codex.stop()
            proxy.close()
            stop_proc(daemon, signal.SIGTERM)


if __name__ == "__main__":
    main()
