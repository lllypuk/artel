"""Isolated E2E acceptance for Epic 4b: post-turn initiator callback receiver and Codex App Server adapter."""
import base64
import hashlib
import json
import os
from pathlib import Path
import queue
import re
import select
import shlex
import signal
import socket
import struct
import subprocess
import tempfile
import threading
import time
import uuid

from verified_tls import VerifiedHTTPSConnection, connect_tls, fixture_tls, relay_response, request_body

BIN = Path(os.environ["ARTEL_TEST_BIN_DIR"])
WS_GUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"


class FakeCodexAppServer:
    """Isolated local Unix WebSocket JSON-RPC fake simulating Codex App Server 0.177.4."""

    def __init__(self, socket_path: Path, thread_id: str):
        self.socket_path = socket_path
        self.thread_id = thread_id
        self.known_threads = {thread_id}
        self._lock = threading.Lock()
        # Modes: normal | non_ws | unsupported_read | omit_status | overload_init | overload_read | unloaded_read |
        #        drop_after_turn_start | delay_turn_start | hold_turn_start_response | hold_resume |
        #        turn_start_err_closed | turn_start_empty_result
        self._mode = "normal"
        self._thread_status = "idle"
        self._resume_status = None  # defaults to _thread_status when None
        self._delay_event = threading.Event()
        self.turn_started_event = threading.Event()
        self._resume_delay_event = threading.Event()
        self.resume_started_event = threading.Event()
        self.methods = []
        self.resume_params = []
        self.turn_params = []
        self.raw_frames = []
        self.dialogue_replies = []
        self._sock = None
        self._thread = None
        self._running = False

    def set_state(self, mode=None, thread_status=None, resume_status="KEEP"):
        with self._lock:
            if mode is not None:
                self._mode = mode
            if thread_status is not None:
                self._thread_status = thread_status
            if resume_status != "KEEP":
                self._resume_status = resume_status

    def add_thread(self, thread_id: str):
        with self._lock:
            self.known_threads.add(thread_id)

    def release_delay(self):
        self._delay_event.set()

    def reset_delay(self):
        self._delay_event.clear()
        self.turn_started_event.clear()

    def release_resume(self):
        self._resume_delay_event.set()

    def reset_resume(self):
        self._resume_delay_event.clear()
        self.resume_started_event.clear()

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
        self._resume_delay_event.set()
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
                    res_status = self._resume_status
                if rpc_id is None:
                    continue
                if not self._reply(conn, rpc_id, method, params, mode, status, res_status):
                    return
        except OSError:
            return
        finally:
            try:
                conn.close()
            except OSError:
                pass

    def _reply(self, conn, rpc_id, method, params, mode, status, res_status):
        def send_result(res):
            raw = json.dumps({"jsonrpc": "2.0", "id": rpc_id, "result": res}).encode("utf-8")
            _write_ws_frame(conn, 0x1, raw)
            return True

        def send_err(code, message):
            raw = json.dumps({"jsonrpc": "2.0", "id": rpc_id, "error": {"code": code, "message": message}}).encode("utf-8")
            _write_ws_frame(conn, 0x1, raw)
            return True

        if method == "initialize":
            if mode == "overload_init":
                return send_err(-32001, "Server overloaded; retry later.")
            return send_result({"userAgent": "codex-fake/0.177.4"})
        if method == "thread/read":
            if mode == "overload_read":
                return send_err(-32001, "Server overloaded; retry later.")
            if mode == "unloaded_read":
                return send_err(-32600, f"thread/read failed: thread not loaded: {params['threadId']}")
            if mode == "unsupported_read":
                return send_err(-32601, "Method not found")
            tid = params.get("threadId")
            with self._lock:
                known = tid in self.known_threads
            if not known:
                return send_err(-32004, "thread not found")
            if mode == "omit_status":
                return send_result({"thread": {"id": tid}})
            return send_result({"thread": {"id": tid, "status": {"type": status}}})
        if method == "thread/resume":
            tid = params.get("threadId")
            with self._lock:
                self.resume_params.append(params)
                known = tid in self.known_threads
            if not known:
                return send_err(-32004, "thread not found")
            if mode == "hold_resume":
                self.resume_started_event.set()
                self._resume_delay_event.wait(timeout=10)
            eff_status = res_status if res_status is not None else status
            return send_result({"thread": {"id": tid, "status": {"type": eff_status}}})
        if method == "turn/start":
            with self._lock:
                self.turn_params.append(params)
                idx = len(self.turn_params)
            self.turn_started_event.set()
            if mode == "turn_start_err_closed":
                return send_err(-32603, "connection closed after submitting turn")
            if mode == "turn_start_empty_result":
                return send_result({})
            if mode == "drop_after_turn_start":
                return False
            if mode == "delay_turn_start":
                self._delay_event.wait(timeout=10)
                return False
            if mode == "hold_turn_start_response":
                self._delay_event.wait(timeout=10)
                return send_result({"turn": {"id": f"fake-turn-{idx}"}})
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
    """Loopback TCP/HTTP proxy supporting mid-stream SSE drops."""

    def __init__(self, upstream_host, upstream_port):
        self._lock = threading.Lock()
        self._upstream = (upstream_host, upstream_port)
        self._stream_conns = []
        self._active = set()
        self._closed = False
        self._sock = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
        self._sock.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
        self._sock.bind(("127.0.0.1", 0))
        self._sock.listen(64)
        self._sock.settimeout(0.1)
        self.port = self._sock.getsockname()[1]
        self._tls = fixture_tls(self._sock, (upstream_host, upstream_port))
        self.endpoint = f"https://127.0.0.1:{self.port}"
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
            raw_client = client
            raw_client.settimeout(5)
            client = self._tls.wrap_socket(raw_client, server_side=True)
            client.settimeout(None)
            with self._lock:
                self._active.discard(raw_client)
                self._active.add(client)
            upstream = connect_tls(host, port)
            upstream.settimeout(None)
            with self._lock:
                self._active.add(upstream)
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
            upstream.sendall(b"\r\n".join(rewritten) + b"\r\n\r\n" + request_body(client, head_raw, rest))
            if is_stream:
                with self._lock:
                    self._stream_conns.append((client, upstream))
            relay_response(client, upstream)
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

def run_cli(env, args, expect_rc=0):
    if len(args) >= 2 and args[0] == "requests" and args[1] == "create" and "--protocol" not in args and "--execution-mode" not in args:
        args = [*args, "--protocol", "review_flow_v1"]
    proc = subprocess.run(
        [str(BIN / "artelctl"), *args],
        env=env,
        capture_output=True,
        text=True,
        timeout=20,
    )
    if expect_rc is not None and proc.returncode != expect_rc:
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


def parse_callback_id_from_turn_payload(payload_text: str) -> str:
    m = re.search(r"^callback_id=([0-9a-f-]{36})$", payload_text, re.MULTILINE)
    assert m is not None, f"turn/start payload missing callback_id: {payload_text!r}"
    return m.group(1)


def parse_commands_from_turn_payload(payload_text: str):
    """Extract callback_id and the exact CLI commands embedded in artel_callback_v1."""
    cb_id = parse_callback_id_from_turn_payload(payload_text)
    m_det = re.search(r"\((artelctl callbacks details --callback [0-9a-f-]{36})\)", payload_text)
    m_ack = re.search(r"\((artelctl callbacks ack --callback [0-9a-f-]{36} --expected-version <VER>)\)", payload_text)
    m_rep = re.search(
        r"\((artelctl callbacks confirm-reply --callback [0-9a-f-]{36} --expected-version <NEXT_VER>)\)",
        payload_text,
    )
    assert m_det and m_ack and m_rep, f"missing expected CLI commands in payload: {payload_text!r}"
    return cb_id, m_det.group(1), m_ack.group(1), m_rep.group(1)


def run_verbatim_cmd(env, cmd_str, extra_args=(), expect_rc=0):
    argv = shlex.split(cmd_str)
    assert argv and argv[0] == "artelctl", f"unexpected command: {argv!r}"
    proc = subprocess.run(
        [*argv, *extra_args],
        env=env,
        capture_output=True,
        text=True,
        timeout=20,
    )
    if expect_rc is not None and proc.returncode != expect_rc:
        raise AssertionError(
            f"{argv} {extra_args} exited {proc.returncode}, want {expect_rc}\nstdout={proc.stdout}\nstderr={proc.stderr}"
        )
    return proc


def fake_initiator_handle_turn(
    initiator_env, fake_codex, turn_payload_text, ack_key=None, rep_key=None, saw_dispatching=None
):
    """Simulate the initiator executing the exact verbatim CLI commands from turn/start.

    Uses ONLY the initiator's ambient ARTEL_ENDPOINT / ARTEL_TOKEN_FILE / PATH (zero
    harness-injected endpoint or token flags), waits while state is dispatching, claims
    processing via ack before posting a reply, never posts on duplicate/conflict/unknown,
    and confirms the reply via confirm-reply.
    """
    cb_id, det_cmd, ack_cmd_tpl, rep_cmd_tpl = parse_commands_from_turn_payload(turn_payload_text)
    details = None
    deadline = time.monotonic() + 5.0
    while time.monotonic() < deadline:
        details = json.loads(run_verbatim_cmd(initiator_env, det_cmd).stdout)
        if details["callback"]["state"] == "dispatching":
            if saw_dispatching is not None:
                saw_dispatching.set()
            time.sleep(0.05)
            continue
        break

    cb = details["callback"]
    if cb["state"] != "accepted":
        return False, details, None, None

    ack_req_id = ack_key or str(uuid.uuid4())
    ack_cmd = ack_cmd_tpl.replace("<VER>", str(cb["version"]))
    ack_proc = run_verbatim_cmd(initiator_env, ack_cmd, extra_args=("--request-id", ack_req_id), expect_rc=None)
    if ack_proc.returncode != 0:
        # Conflict or failure on ack: MUST NOT publish a reply!
        return False, details, None, None
    proc_cb = json.loads(ack_proc.stdout)

    # Publish one concise Russian reply in the original dialogue ONLY after own ack succeeded.
    kind = cb["kind"]
    if kind == "decision_requested" and details.get("decision"):
        d = details["decision"]
        opts = ", ".join(d["options"])
        fake_codex.dialogue_replies.append(
            f"Требуется решение по запросу {cb['request_id']}: {d['question']} Варианты: {opts}. Рекомендация: {d['recommendation']}."
        )
    elif kind == "request_completed":
        text = run_verbatim_cmd(initiator_env, det_cmd, extra_args=("--format", "text")).stdout.strip()
        fake_codex.dialogue_replies.append(f"Запрос {cb['request_id']} завершён локально.\n{text}")
    else:
        fake_codex.dialogue_replies.append(f"Запрос {cb['request_id']} заблокирован ({cb.get('block_source', 'unknown')}).")

    rep_req_id = rep_key or str(uuid.uuid4())
    rep_cmd = rep_cmd_tpl.replace("<NEXT_VER>", str(proc_cb["version"]))
    rep_cb = json.loads(run_verbatim_cmd(initiator_env, rep_cmd, extra_args=("--request-id", rep_req_id)).stdout)
    return True, details, proc_cb, rep_cb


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
        raise AssertionError(
            f"timed out waiting for receiver event; seen={seen} stderr={self.proc.stderr.read() if self.proc.poll() is not None else ''}"
        )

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
            # Ambient initiator CLI context: allows verbatim commands from artel_callback_v1
            # to target the isolated daemon without embedding paths or secrets in payloads.
            initiator_env = dict(
                env,
                ARTEL_ENDPOINT=endpoint,
                ARTEL_TOKEN_FILE=str(token_file),
                PATH=f"{BIN}:{env.get('PATH', '')}",
            )

            proj = json.loads(
                run_cli(env, ["projects", "register", *owner_flags, "--name", "CB Pilot", "--root", str(repo_dir)]).stdout
            )
            req1 = json.loads(
                run_cli(
                    env,
                    ["requests", "create", *owner_flags, "--project", proj["id"], "--goal", "SECRET_GOAL_CANARY_E2E"],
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

            # Auth isolation: agent grant rejected by CLI (exit 2) and HTTP API (401).
            run_cli(env, ["callbacks", "list", "--endpoint", endpoint, "--agent-file", str(coord1_file)], expect_rc=2)
            conn = VerifiedHTTPSConnection("127.0.0.1", proxy.port, timeout=5)
            conn.request("GET", "/acp/v1/callbacks", headers={"Authorization": "Bearer " + coord1_grant["token"]})
            assert conn.getresponse().status == 401
            conn.close()

            # Scenario 1: Connect-time client support diagnostics (agterm, non-WS, omit_status, unsupported_read).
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

            # Missing status on thread/read must be diagnosed as unsupported_client at connect time!
            fake_codex.set_state(mode="omit_status")
            res_omit = run_cli(
                env,
                ["callbacks", "check", "--client", "codex", "--codex-socket", str(codex_sock), "--conversation", thread_id],
                expect_rc=3,
            )
            assert json.loads(res_omit.stdout)["reason"] == "unsupported_client"

            run_cli(env, ["callbacks", "bind", *owner_flags, "--request", req1_id, "--client", "codex", "--conversation", thread_id])
            agterm_session = str(uuid.uuid4())
            agterm_bind = json.loads(
                run_cli(
                    env,
                    ["notifications", "bind", *owner_flags, "--request", req1_id, "--client", "agterm", "--session", agterm_session],
                ).stdout
            )
            assert agterm_bind["delivery_mode"] == "notify_only"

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

            # Scenario 2: Active turn (on read AND when resume observes active after idle read) -> turn ends ->
            # single reply driven by delivered turn/start payload + duplicate delivery produces zero second reply!
            fake_codex.set_state(mode="normal", thread_status="idle", resume_status="active")
            res_ok = run_cli(
                env,
                ["callbacks", "check", *owner_flags, "--request", req1_id, "--client", "codex", "--codex-socket", str(codex_sock)],
                expect_rc=0,
            )
            assert json.loads(res_ok.stdout)["supported"]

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
            # Even though thread/read returned idle, thread/resume observed active -> MUST refuse turn/start!
            receiver.wait_for(lambda e: e.get("type") == "retryable_failure" and e.get("failure_reason") == "session_busy")
            assert len(fake_codex.resume_params) >= 1 and len(fake_codex.turn_params) == 0

            # Turn finishes (both read and resume see idle) -> hold turn/start receipt to exercise the
            # real dispatching -> accepted race window before the initiator executes verbatim CLI commands!
            fake_codex.reset_delay()
            fake_codex.set_state(mode="hold_turn_start_response", thread_status="idle", resume_status=None)
            assert fake_codex.turn_started_event.wait(timeout=10), "expected held turn/start to arrive"
            assert len(fake_codex.turn_params) == 1
            assert set(fake_codex.turn_params[0].keys()) == {"threadId", "input"}
            delivered_payload = fake_codex.turn_params[0]["input"][0]["text"]
            cb1_id = parse_callback_id_from_turn_payload(delivered_payload)

            # Start the fake initiator BEFORE turn/start response returns to callbacks receive!
            ack_key = str(uuid.uuid4())
            rep_key = str(uuid.uuid4())
            saw_dispatching = threading.Event()
            init_out = {}

            def _run_initiator():
                init_out["res"] = fake_initiator_handle_turn(
                    initiator_env,
                    fake_codex,
                    delivered_payload,
                    ack_key=ack_key,
                    rep_key=rep_key,
                    saw_dispatching=saw_dispatching,
                )

            init_thread = threading.Thread(target=_run_initiator, daemon=True)
            init_thread.start()
            assert saw_dispatching.wait(timeout=5), "expected initiator to observe dispatching before turn/start receipt"
            time.sleep(0.2)
            # While dispatching, the initiator MUST wait with ZERO ack and ZERO dialogue reply!
            assert len(fake_codex.dialogue_replies) == 0
            show_disp = json.loads(run_cli(env, ["callbacks", "show", *owner_flags, "--callback", cb1_id]).stdout)
            assert show_disp["callback"]["state"] == "dispatching"
            assert show_disp["callback"]["accepted_at"] is None
            assert show_disp["callback"]["processing_confirmed_at"] is None
            assert show_disp["callback"]["replied_at"] is None

            # Now release the turn/start receipt -> receiver records accepted -> initiator completes single reply!
            fake_codex.release_delay()
            acc_ev = receiver.wait_for(lambda e: e.get("type") == "accepted")
            assert cb1_id == acc_ev["callback_id"]
            init_thread.join(timeout=10)
            assert not init_thread.is_alive(), "initiator thread did not complete after accepted"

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

            replied, details1, proc_cb, replied_cb = init_out["res"]
            assert replied and details1["decision"]["id"] == dec["id"]
            assert proc_cb["state"] == "processing" and proc_cb["processing_confirmed_at"] is not None
            assert replied_cb["state"] == "replied" and replied_cb["replied_at"] is not None
            assert len(fake_codex.dialogue_replies) == 1 and "Рекомендация: SECRET_OPT_JSON" in fake_codex.dialogue_replies[0]

            # Re-delivering the exact same turn/start payload to the fake initiator MUST NOT publish a second reply!
            dup_replied, _, _, _ = fake_initiator_handle_turn(initiator_env, fake_codex, delivered_payload)
            assert not dup_replied and len(fake_codex.dialogue_replies) == 1

            # Lost ack & confirm-reply replays succeed with original request-id; duplicate with new key fails (409).
            ack_replay = json.loads(
                run_cli(
                    env,
                    [
                        "callbacks",
                        "ack",
                        *owner_flags,
                        "--callback",
                        cb1_id,
                        "--expected-version",
                        str(details1["callback"]["version"]),
                        "--request-id",
                        ack_key,
                    ],
                ).stdout
            )
            assert ack_replay["version"] == proc_cb["version"]
            rep_replay = json.loads(
                run_cli(
                    env,
                    [
                        "callbacks",
                        "confirm-reply",
                        *owner_flags,
                        "--callback",
                        cb1_id,
                        "--expected-version",
                        str(proc_cb["version"]),
                        "--request-id",
                        rep_key,
                    ],
                ).stdout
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

            # Execute generated requests commands from callbacks details verbatim in initiator_env
            # (zero owner_flags!), plus confirm --agent-file does not escalate to ARTEL_TOKEN_FILE.
            req_from_cmd = json.loads(run_verbatim_cmd(initiator_env, details1["commands"]["show_request"]).stdout)
            assert req_from_cmd["id"] == req1_id
            decs_from_cmd = json.loads(run_verbatim_cmd(initiator_env, details1["commands"]["list_decisions"]).stdout)
            assert any(item["id"] == dec["id"] for item in decs_from_cmd["items"])
            # Agent grant boundary inside initiator_env (with ARTEL_ENDPOINT + ARTEL_TOKEN_FILE set):
            # explicit --agent-file MUST stay isolated and be rejected on owner-only answer (HTTP 403).
            agent_ans = run_cli(
                initiator_env,
                [
                    "requests",
                    "answer",
                    "--endpoint",
                    endpoint,
                    "--agent-file",
                    str(coord1_file),
                    "--decision",
                    dec["id"],
                    "--choice",
                    "SECRET_OPT_TEXT",
                ],
                expect_rc=1,
            )
            assert "HTTP 403" in agent_ans.stderr, agent_ans.stderr

            # Answer decision using the exact generated command from details1["commands"]["answer_decision"]!
            ans_cmd = details1["commands"]["answer_decision"].replace("<EXACT_OPTION_TEXT>", "SECRET_OPT_JSON")
            run_verbatim_cmd(initiator_env, ans_cmd)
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
            run_cli(env, ["requests", "move", "--endpoint", endpoint, "--agent-file", str(coord1_file), "--card", card1["id"], "--state", "review", "--review-action", "accept", "--reason", "ok", "--expected-version", "3"])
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

            # Reconnect client -> saved completion event delivered once and handled from turn/start payload!
            fake_codex.set_state(mode="normal", thread_status="idle", resume_status=None)
            fake_codex.start()
            receiver.wait_for(lambda e: e.get("type") == "accepted" and e.get("kind") == "request_completed")
            assert len(fake_codex.turn_params) == 2
            comp_payload = fake_codex.turn_params[1]["input"][0]["text"]
            cb_comp_id = parse_callback_id_from_turn_payload(comp_payload)
            # Accepted alone does NOT prove processing or reply!
            show_comp_acc = json.loads(run_cli(env, ["callbacks", "show", *owner_flags, "--callback", cb_comp_id]).stdout)
            assert show_comp_acc["callback"]["state"] == "accepted"
            assert show_comp_acc["callback"]["accepted_at"] is not None
            assert show_comp_acc["callback"]["processing_confirmed_at"] is None
            assert show_comp_acc["callback"]["replied_at"] is None

            cb_text = run_cli(env, ["callbacks", "details", *owner_flags, "--callback", cb_comp_id, "--format", "text"]).stdout
            res_text = run_cli(env, ["requests", "result", *owner_flags, "--request", req1_id, "--format", "text"]).stdout
            assert cb_text == res_text and "SECRET_SUMMARY_E2E" in cb_text
            assert "SECRET_SUMMARY_E2E" not in "\n".join(fake_codex.raw_frames)
            assert "SECRET_VERIF_E2E" not in "\n".join(fake_codex.raw_frames)
            comp_ok, comp_details, _, _ = fake_initiator_handle_turn(initiator_env, fake_codex, comp_payload)
            assert comp_ok and len(fake_codex.dialogue_replies) == 2
            # Execute generated show_result command verbatim in initiator_env!
            res_from_cmd = run_verbatim_cmd(initiator_env, comp_details["commands"]["show_result"], extra_args=("--format", "text")).stdout
            assert res_from_cmd == res_text
            receiver.stop()
            receiver = None

            # Scenario 3: Ambiguous post-turn/start RPC error ({-32603, "connection closed after submitting turn"})
            # AND empty result:{} on turn/start -> MUST become unknown (accepted_at=None) with ZERO second turn/start!
            req_amb = json.loads(
                run_cli(env, ["requests", "create", *owner_flags, "--project", proj["id"], "--goal", "Ambiguous turn/start checks"]).stdout
            )
            req_amb_id = req_amb["id"]
            coord_amb_file = priv / "coord-amb.grant"
            run_cli(env, ["requests", "credential", *owner_flags, "--request", req_amb_id, "--participant", "coordinator", "--output", str(coord_amb_file)])
            run_cli(env, ["requests", "start", "--endpoint", endpoint, "--agent-file", str(coord_amb_file)])
            run_cli(env, ["callbacks", "bind", *owner_flags, "--request", req_amb_id, "--client", "codex", "--conversation", thread_id])
            run_cli(
                env,
                [
                    "requests",
                    "ask",
                    "--endpoint",
                    endpoint,
                    "--agent-file",
                    str(coord_amb_file),
                    "--question",
                    "Ambiguous error test",
                    "--scope",
                    "cli",
                    "--option",
                    "a",
                    "--option",
                    "b",
                    "--recommendation",
                    "a",
                ],
            )
            fake_codex.set_state(mode="turn_start_err_closed", thread_status="idle", resume_status=None)
            turns_before = len(fake_codex.turn_params)
            cursor_amb = priv / "cb-amb.cursor.json"
            receiver = ReceiverRunner(
                env,
                [
                    "callbacks",
                    "receive",
                    *owner_flags,
                    "--request",
                    req_amb_id,
                    "--client",
                    "codex",
                    "--codex-socket",
                    str(codex_sock),
                    "--cursor-file",
                    str(cursor_amb),
                    "--retry-interval",
                    "100ms",
                ],
            )
            amb_ev = receiver.wait_for(lambda e: e.get("type") == "unknown")
            cb_amb_id = amb_ev["callback_id"]
            assert amb_ev["unknown_reason"] == "ambiguous_response"
            time.sleep(0.35)
            # Zero automatic second turn/start and zero false accepted_at!
            assert len(fake_codex.turn_params) == turns_before + 1
            amb_show = json.loads(run_cli(env, ["callbacks", "show", *owner_flags, "--callback", cb_amb_id]).stdout)
            assert amb_show["callback"]["state"] == "unknown" and amb_show["callback"]["accepted_at"] is None
            receiver.stop()

            # Explicitly resolve unknown -> pending, now return empty result:{} on turn/start -> MUST NOT record accepted_at!
            run_cli(
                env,
                ["callbacks", "resolve", *owner_flags, "--callback", cb_amb_id, "--action", "pending", "--expected-version", str(amb_show["callback"]["version"])],
            )
            fake_codex.set_state(mode="turn_start_empty_result", thread_status="idle", resume_status=None)
            turns_before = len(fake_codex.turn_params)
            receiver = ReceiverRunner(
                env,
                [
                    "callbacks",
                    "receive",
                    *owner_flags,
                    "--request",
                    req_amb_id,
                    "--client",
                    "codex",
                    "--codex-socket",
                    str(codex_sock),
                    "--cursor-file",
                    str(cursor_amb),
                    "--retry-interval",
                    "100ms",
                ],
            )
            empty_ev = receiver.wait_for(lambda e: e.get("type") == "unknown")
            assert empty_ev["unknown_reason"] == "ambiguous_response"
            time.sleep(0.35)
            assert len(fake_codex.turn_params) == turns_before + 1
            empty_show = json.loads(run_cli(env, ["callbacks", "show", *owner_flags, "--callback", cb_amb_id]).stdout)
            assert empty_show["callback"]["state"] == "unknown" and empty_show["callback"]["accepted_at"] is None
            receiver.stop()
            receiver = None
            run_cli(
                env,
                ["callbacks", "resolve", *owner_flags, "--callback", cb_amb_id, "--action", "dismissed", "--expected-version", str(empty_show["callback"]["version"])],
            )

            # Scenario 4: Real work_blocked + socket drop after turn/start + daemon SIGKILL during dispatching.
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

            fake_codex.set_state(mode="drop_after_turn_start", thread_status="idle", resume_status=None)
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
            # Verify generated request_channel command from work_blocked details works verbatim in initiator_env
            # and retrieves the real block message from the isolated daemon!
            blk_details = json.loads(
                run_cli(initiator_env, ["callbacks", "details", "--callback", cb_blk_id]).stdout
            )
            chan_from_cmd = json.loads(run_verbatim_cmd(initiator_env, blk_details["commands"]["request_channel"]).stdout)
            assert len(chan_from_cmd["items"]) >= 1, chan_from_cmd
            turns_before_restart = len(fake_codex.turn_params)
            receiver.stop()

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

            blk_show = json.loads(run_cli(env, ["callbacks", "show", *owner_flags, "--callback", cb_blk_id]).stdout)
            run_cli(
                env,
                ["callbacks", "resolve", *owner_flags, "--callback", cb_blk_id, "--action", "pending", "--expected-version", str(blk_show["callback"]["version"])],
            )
            fake_codex.reset_delay()
            fake_codex.set_state(mode="delay_turn_start", thread_status="idle", resume_status=None)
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

            daemon, port = start_daemon(env, data_dir, token_file)
            proxy.set_upstream("127.0.0.1", port)
            blk_after_kill = json.loads(run_cli(env, ["callbacks", "show", *owner_flags, "--callback", cb_blk_id]).stdout)
            assert blk_after_kill["callback"]["state"] == "unknown"
            assert blk_after_kill["callback"]["unknown_reason"] == "daemon_restart"

            # Rebind req2 to a new conversation while cb_blk_id is unknown -> zero auto-dispatch,
            # resolve --action accepted on revoked binding fails (409) leaving unknown intact,
            # and explicit resolve --action pending cleanly hands off to the new binding!
            thread_d = str(uuid.uuid4())
            fake_codex.add_thread(thread_d)
            b_req2_new = json.loads(
                run_cli(
                    env,
                    [
                        "callbacks",
                        "bind",
                        *owner_flags,
                        "--request",
                        req2_id,
                        "--client",
                        "codex",
                        "--conversation",
                        thread_d,
                        "--expected-version",
                        "1",
                    ],
                ).stdout
            )
            assert len(json.loads(run_cli(env, ["callbacks", "list", *owner_flags, "--request", req2_id, "--binding", b_req2_new["id"]]).stdout)["callbacks"]) == 0
            res_acc_revoked = run_cli(
                initiator_env,
                [
                    "callbacks",
                    "resolve",
                    "--callback",
                    cb_blk_id,
                    "--action",
                    "accepted",
                    "--expected-version",
                    str(blk_after_kill["callback"]["version"]),
                ],
                expect_rc=1,
            )
            assert "409" in res_acc_revoked.stderr or "conflict" in res_acc_revoked.stderr.lower(), res_acc_revoked.stderr
            res_pend_key = str(uuid.uuid4())
            res_pend = json.loads(
                run_cli(
                    initiator_env,
                    [
                        "callbacks",
                        "resolve",
                        "--callback",
                        cb_blk_id,
                        "--action",
                        "pending",
                        "--expected-version",
                        str(blk_after_kill["callback"]["version"]),
                        "--request-id",
                        res_pend_key,
                    ],
                ).stdout
            )
            assert res_pend["state"] == "superseded" and res_pend["replacement_callback_id"]
            # Idempotent replay of resolve --action pending returns identical receipt.
            res_pend_replay = json.loads(
                run_cli(
                    initiator_env,
                    [
                        "callbacks",
                        "resolve",
                        "--callback",
                        cb_blk_id,
                        "--action",
                        "pending",
                        "--expected-version",
                        str(blk_after_kill["callback"]["version"]),
                        "--request-id",
                        res_pend_key,
                    ],
                ).stdout
            )
            assert res_pend_replay["replacement_callback_id"] == res_pend["replacement_callback_id"]
            listed_d = json.loads(
                run_cli(env, ["callbacks", "list", *owner_flags, "--request", req2_id, "--binding", b_req2_new["id"]]).stdout
            )
            assert len(listed_d["callbacks"]) == 1 and listed_d["callbacks"][0]["id"] == res_pend["replacement_callback_id"]

            # Scenario 5: Binding revoke/replace race during held thread/resume -> 409 conflict;
            # unacked accepted superseded & handed off to new conversation; old fresh ack rejected (409);
            # committed ack replay succeeds after unbind and produces zero duplicates on rebind.
            thread_a = str(uuid.uuid4())
            thread_b = str(uuid.uuid4())
            thread_c = str(uuid.uuid4())
            fake_codex.add_thread(thread_a)
            fake_codex.add_thread(thread_b)
            fake_codex.add_thread(thread_c)

            req3 = json.loads(
                run_cli(env, ["requests", "create", *owner_flags, "--project", proj["id"], "--goal", "Binding race guard"]).stdout
            )
            req3_id = req3["id"]
            coord3_file = priv / "coord3.grant"
            run_cli(env, ["requests", "credential", *owner_flags, "--request", req3_id, "--participant", "coordinator", "--output", str(coord3_file)])
            run_cli(env, ["requests", "start", "--endpoint", endpoint, "--agent-file", str(coord3_file)])
            run_cli(env, ["callbacks", "bind", *owner_flags, "--request", req3_id, "--client", "codex", "--conversation", thread_a])
            run_cli(
                env,
                [
                    "requests",
                    "ask",
                    "--endpoint",
                    endpoint,
                    "--agent-file",
                    str(coord3_file),
                    "--question",
                    "Binding switch choice",
                    "--scope",
                    "cli",
                    "--option",
                    "keep",
                    "--option",
                    "switch",
                    "--recommendation",
                    "switch",
                ],
            )
            fake_codex.reset_resume()
            fake_codex.set_state(mode="hold_resume", thread_status="idle", resume_status=None)
            cursor3 = priv / "cb3.cursor.json"
            receiver = ReceiverRunner(
                env,
                [
                    "callbacks",
                    "receive",
                    *owner_flags,
                    "--request",
                    req3_id,
                    "--client",
                    "codex",
                    "--codex-socket",
                    str(codex_sock),
                    "--cursor-file",
                    str(cursor3),
                    "--retry-interval",
                    "100ms",
                ],
            )
            assert fake_codex.resume_started_event.wait(timeout=10), "expected held thread/resume to start"

            # While thread/resume is in flight (callback state=dispatching), BOTH unbind and bind replace MUST fail with 409!
            unbind_race = run_cli(
                env,
                ["callbacks", "unbind", *owner_flags, "--request", req3_id, "--expected-version", "1"],
                expect_rc=1,
            )
            assert "409" in unbind_race.stderr or "conflict" in unbind_race.stderr.lower(), unbind_race.stderr
            rebind_race = run_cli(
                env,
                [
                    "callbacks",
                    "bind",
                    *owner_flags,
                    "--request",
                    req3_id,
                    "--client",
                    "codex",
                    "--conversation",
                    thread_b,
                    "--expected-version",
                    "1",
                ],
                expect_rc=1,
            )
            assert "409" in rebind_race.stderr or "conflict" in rebind_race.stderr.lower(), rebind_race.stderr

            # Release thread/resume -> attempt finishes as accepted on thread_id (without ack).
            fake_codex.set_state(mode="normal", thread_status="idle", resume_status=None)
            fake_codex.release_resume()
            acc_a = receiver.wait_for(lambda e: e.get("type") == "accepted")
            cb_a_id = acc_a["callback_id"]
            show_a_before = json.loads(run_cli(env, ["callbacks", "show", *owner_flags, "--callback", cb_a_id]).stdout)
            assert show_a_before["callback"]["state"] == "accepted"

            # Replace binding thread_id -> thread_b: succeeds, supersedes unacked cb_a, materializes & delivers cb_b to thread_b!
            b_new = json.loads(
                run_cli(
                    env,
                    [
                        "callbacks",
                        "bind",
                        *owner_flags,
                        "--request",
                        req3_id,
                        "--client",
                        "codex",
                        "--conversation",
                        thread_b,
                        "--expected-version",
                        "1",
                    ],
                ).stdout
            )
            assert b_new["version"] == 2 and b_new["conversation_id"] == thread_b
            show_a_after = json.loads(run_cli(env, ["callbacks", "show", *owner_flags, "--callback", cb_a_id]).stdout)
            assert show_a_after["callback"]["state"] == "superseded"
            assert show_a_after["callback"]["superseded_reason"] == "binding_changed"
            cb_b_id = show_a_after["callback"]["replacement_callback_id"]
            assert cb_b_id and cb_b_id != cb_a_id

            # Fresh ack on old superseded callback MUST fail (409)!
            run_cli(
                initiator_env,
                [
                    "callbacks",
                    "ack",
                    "--callback",
                    cb_a_id,
                    "--expected-version",
                    str(show_a_before["callback"]["version"]),
                ],
                expect_rc=1,
            )
            run_cli(
                initiator_env,
                [
                    "callbacks",
                    "ack",
                    "--callback",
                    cb_a_id,
                    "--expected-version",
                    str(show_a_after["callback"]["version"]),
                ],
                expect_rc=1,
            )

            # Replacement callback cb_b is automatically delivered to thread_b!
            acc_b = receiver.wait_for(lambda e: e.get("type") == "accepted" and e.get("callback_id") == cb_b_id)
            assert acc_b["callback_id"] == cb_b_id
            receiver.stop()
            receiver = None

            show_b = json.loads(run_cli(initiator_env, ["callbacks", "show", "--callback", cb_b_id]).stdout)
            ack_key_b = str(uuid.uuid4())
            proc_b = json.loads(
                run_cli(
                    initiator_env,
                    [
                        "callbacks",
                        "ack",
                        "--callback",
                        cb_b_id,
                        "--expected-version",
                        str(show_b["callback"]["version"]),
                        "--request-id",
                        ack_key_b,
                    ],
                ).stdout
            )
            assert proc_b["state"] == "processing"

            # Unbind AFTER ack committed: committed ack replay MUST still return 200, confirm-reply succeeds,
            # and rebinding to thread_c MUST NOT create a duplicate callback!
            run_cli(env, ["callbacks", "unbind", *owner_flags, "--request", req3_id, "--expected-version", "2"])
            replay_b = json.loads(
                run_cli(
                    initiator_env,
                    [
                        "callbacks",
                        "ack",
                        "--callback",
                        cb_b_id,
                        "--expected-version",
                        str(show_b["callback"]["version"]),
                        "--request-id",
                        ack_key_b,
                    ],
                ).stdout
            )
            assert replay_b["version"] == proc_b["version"]
            rep_b = json.loads(
                run_cli(
                    initiator_env,
                    ["callbacks", "confirm-reply", "--callback", cb_b_id, "--expected-version", str(proc_b["version"])],
                ).stdout
            )
            assert rep_b["state"] == "replied"
            b_c = json.loads(
                run_cli(
                    env,
                    ["callbacks", "bind", *owner_flags, "--request", req3_id, "--client", "codex", "--conversation", thread_c],
                ).stdout
            )
            listed_c = json.loads(
                run_cli(env, ["callbacks", "list", *owner_flags, "--request", req3_id, "--binding", b_c["id"]]).stdout
            )
            assert len(listed_c["callbacks"]) == 0, listed_c

            # Scenario 6A: Live receiver survives arteld restart during held thread/resume ->
            # RecoverCallbacks moves attempt to unknown/daemon_restart, binding switches thread_e -> thread_f,
            # releasing resume aborts BEFORE turn/start (0 turn/start, unknown preserved), and explicit
            # resolve --action pending cleanly delivers to thread_f!
            thread_e = str(uuid.uuid4())
            thread_f = str(uuid.uuid4())
            thread_g = str(uuid.uuid4())
            fake_codex.add_thread(thread_e)
            fake_codex.add_thread(thread_f)
            fake_codex.add_thread(thread_g)

            req4 = json.loads(
                run_cli(env, ["requests", "create", *owner_flags, "--project", proj["id"], "--goal", "Restart during resume guard"]).stdout
            )
            req4_id = req4["id"]
            coord4_file = priv / "coord4.grant"
            run_cli(env, ["requests", "credential", *owner_flags, "--request", req4_id, "--participant", "coordinator", "--output", str(coord4_file)])
            run_cli(env, ["requests", "start", "--endpoint", endpoint, "--agent-file", str(coord4_file)])
            run_cli(env, ["callbacks", "bind", *owner_flags, "--request", req4_id, "--client", "codex", "--conversation", thread_e])
            run_cli(
                env,
                [
                    "requests",
                    "ask",
                    "--endpoint",
                    endpoint,
                    "--agent-file",
                    str(coord4_file),
                    "--question",
                    "Survive daemon restart during resume",
                    "--scope",
                    "cli",
                    "--option",
                    "yes",
                    "--option",
                    "no",
                    "--recommendation",
                    "yes",
                ],
            )
            fake_codex.reset_resume()
            fake_codex.set_state(mode="hold_resume", thread_status="idle", resume_status=None)
            cursor4 = priv / "cb4.cursor.json"
            receiver = ReceiverRunner(
                env,
                [
                    "callbacks",
                    "receive",
                    *owner_flags,
                    "--request",
                    req4_id,
                    "--client",
                    "codex",
                    "--codex-socket",
                    str(codex_sock),
                    "--cursor-file",
                    str(cursor4),
                    "--retry-interval",
                    "100ms",
                ],
            )
            assert fake_codex.resume_started_event.wait(timeout=10), "expected held thread/resume for req4"
            turns_before_s6 = len(fake_codex.turn_params)
            cb4_list = json.loads(run_cli(env, ["callbacks", "list", *owner_flags, "--request", req4_id]).stdout)["callbacks"]
            assert len(cb4_list) == 1 and cb4_list[0]["state"] == "dispatching", cb4_list
            cb4_id = cb4_list[0]["id"]

            # Keep receiver ALIVE while restarting arteld on the SAME data_dir!
            stop_proc(daemon, signal.SIGKILL)
            proxy.drop_streams()
            daemon, port = start_daemon(env, data_dir, token_file)
            proxy.set_upstream("127.0.0.1", port)

            cb4_after_restart = json.loads(run_cli(env, ["callbacks", "show", *owner_flags, "--callback", cb4_id]).stdout)
            assert cb4_after_restart["callback"]["state"] == "unknown"
            assert cb4_after_restart["callback"]["unknown_reason"] == "daemon_restart"

            # Rebind thread_e -> thread_f while receiver is still alive and blocked in thread/resume.
            b4_f = json.loads(
                run_cli(
                    env,
                    [
                        "callbacks",
                        "bind",
                        *owner_flags,
                        "--request",
                        req4_id,
                        "--client",
                        "codex",
                        "--conversation",
                        thread_f,
                        "--expected-version",
                        "1",
                    ],
                ).stdout
            )
            assert b4_f["conversation_id"] == thread_f
            assert len(json.loads(run_cli(env, ["callbacks", "list", *owner_flags, "--request", req4_id, "--binding", b4_f["id"]]).stdout)["callbacks"]) == 0

            # Release thread/resume: surviving receiver MUST re-check attempt freshness and abort WITHOUT turn/start!
            fake_codex.set_state(mode="normal", thread_status="idle", resume_status=None)
            fake_codex.release_resume()
            receiver.wait_for(lambda e: e.get("type") == "dispatch_aborted" and e.get("callback_id") == cb4_id)
            time.sleep(0.25)
            assert len(fake_codex.turn_params) == turns_before_s6, "stale attempt after daemon restart must NOT call turn/start"
            cb4_still_unk = json.loads(run_cli(env, ["callbacks", "show", *owner_flags, "--callback", cb4_id]).stdout)
            assert cb4_still_unk["callback"]["state"] == "unknown"
            assert cb4_still_unk["callback"]["unknown_reason"] == "daemon_restart"

            # Explicit owner resolve --action pending now hands off cleanly to thread_f and delivers ONCE!
            res_cb4 = json.loads(
                run_cli(
                    initiator_env,
                    [
                        "callbacks",
                        "resolve",
                        "--callback",
                        cb4_id,
                        "--action",
                        "pending",
                        "--expected-version",
                        str(cb4_still_unk["callback"]["version"]),
                    ],
                ).stdout
            )
            cb4_rep_id = res_cb4["replacement_callback_id"]
            assert res_cb4["state"] == "superseded" and cb4_rep_id
            receiver.wait_for(lambda e: e.get("type") == "accepted" and e.get("callback_id") == cb4_rep_id)
            assert len(fake_codex.turn_params) == turns_before_s6 + 1
            assert fake_codex.turn_params[-1]["threadId"] == thread_f
            receiver.stop()
            receiver = None

            # Scenario 6B: Daemon unreachable when thread/resume finishes -> pre-send guard aborts WITHOUT turn/start!
            req5 = json.loads(
                run_cli(env, ["requests", "create", *owner_flags, "--project", proj["id"], "--goal", "Daemon down before turn/start"]).stdout
            )
            req5_id = req5["id"]
            coord5_file = priv / "coord5.grant"
            run_cli(env, ["requests", "credential", *owner_flags, "--request", req5_id, "--participant", "coordinator", "--output", str(coord5_file)])
            run_cli(env, ["requests", "start", "--endpoint", endpoint, "--agent-file", str(coord5_file)])
            run_cli(env, ["callbacks", "bind", *owner_flags, "--request", req5_id, "--client", "codex", "--conversation", thread_g])
            run_cli(
                env,
                [
                    "requests",
                    "ask",
                    "--endpoint",
                    endpoint,
                    "--agent-file",
                    str(coord5_file),
                    "--question",
                    "Daemon unreachable before send",
                    "--scope",
                    "cli",
                    "--option",
                    "a",
                    "--option",
                    "b",
                    "--recommendation",
                    "a",
                ],
            )
            fake_codex.reset_resume()
            fake_codex.set_state(mode="hold_resume", thread_status="idle", resume_status=None)
            cursor5 = priv / "cb5.cursor.json"
            receiver = ReceiverRunner(
                env,
                [
                    "callbacks",
                    "receive",
                    *owner_flags,
                    "--request",
                    req5_id,
                    "--client",
                    "codex",
                    "--codex-socket",
                    str(codex_sock),
                    "--cursor-file",
                    str(cursor5),
                    "--retry-interval",
                    "100ms",
                ],
            )
            assert fake_codex.resume_started_event.wait(timeout=10), "expected held thread/resume for req5"
            turns_before_down = len(fake_codex.turn_params)
            cb5_id = json.loads(run_cli(env, ["callbacks", "list", *owner_flags, "--request", req5_id]).stdout)["callbacks"][0]["id"]

            # Stop daemon and DO NOT restart before releasing thread/resume!
            stop_proc(daemon, signal.SIGKILL)
            proxy.drop_streams()
            fake_codex.set_state(mode="normal", thread_status="idle", resume_status=None)
            fake_codex.release_resume()
            time.sleep(0.4)
            assert len(fake_codex.turn_params) == turns_before_down, "must NOT launch turn/start while daemon is unreachable"

            # Restart daemon: cb5 is unknown/daemon_restart and surviving receiver does NOT overwrite or retry it!
            daemon, port = start_daemon(env, data_dir, token_file)
            proxy.set_upstream("127.0.0.1", port)
            receiver.wait_for(lambda e: e.get("type") == "recovery_required" and e.get("callback_id") == cb5_id)
            time.sleep(0.3)
            assert len(fake_codex.turn_params) == turns_before_down
            cb5_after = json.loads(run_cli(env, ["callbacks", "show", *owner_flags, "--callback", cb5_id]).stdout)
            assert cb5_after["callback"]["state"] == "unknown" and cb5_after["callback"]["unknown_reason"] == "daemon_restart"
            receiver.stop()
            receiver = None

            # Scenario 7: Codex App Server temporary overload (-32001) on initialize AND thread/read ->
            # check reports client_unavailable (exit 3), receive stays running with backoff (NOT exit 3),
            # and delivers ONCE automatically when overload clears without restarting receive!
            thread_h = str(uuid.uuid4())
            fake_codex.add_thread(thread_h)
            req6 = json.loads(
                run_cli(env, ["requests", "create", *owner_flags, "--project", proj["id"], "--goal", "Overload -32001 recovery"]).stdout
            )
            req6_id = req6["id"]
            coord6_file = priv / "coord6.grant"
            run_cli(env, ["requests", "credential", *owner_flags, "--request", req6_id, "--participant", "coordinator", "--output", str(coord6_file)])
            run_cli(env, ["requests", "start", "--endpoint", endpoint, "--agent-file", str(coord6_file)])
            run_cli(env, ["callbacks", "bind", *owner_flags, "--request", req6_id, "--client", "codex", "--conversation", thread_h])
            run_cli(
                env,
                [
                    "requests",
                    "ask",
                    "--endpoint",
                    endpoint,
                    "--agent-file",
                    str(coord6_file),
                    "--question",
                    "Recover after -32001 overload",
                    "--scope",
                    "cli",
                    "--option",
                    "ok",
                    "--option",
                    "wait",
                    "--recommendation",
                    "ok",
                ],
            )
            turns_before_s7 = len(fake_codex.turn_params)

            # Phase 1: -32001 on initialize -> check reports client_unavailable, receive stays alive with backoff!
            fake_codex.set_state(mode="overload_init", thread_status="idle", resume_status=None)
            chk_ov_init = run_cli(
                env,
                ["callbacks", "check", *owner_flags, "--request", req6_id, "--client", "codex", "--codex-socket", str(codex_sock)],
                expect_rc=3,
            )
            rep_ov_init = json.loads(chk_ov_init.stdout)
            assert not rep_ov_init["supported"] and rep_ov_init["reason"] == "client_unavailable", rep_ov_init

            cursor6 = priv / "cb6.cursor.json"
            receiver = ReceiverRunner(
                env,
                [
                    "callbacks",
                    "receive",
                    *owner_flags,
                    "--request",
                    req6_id,
                    "--client",
                    "codex",
                    "--codex-socket",
                    str(codex_sock),
                    "--cursor-file",
                    str(cursor6),
                    "--retry-interval",
                    "100ms",
                ],
            )
            chk_ev_init = receiver.wait_for(lambda e: e.get("type") == "client_check")
            assert chk_ev_init["failure_reason"] == "client_unavailable", chk_ev_init
            receiver.wait_for(lambda e: e.get("type") == "stream_connected")
            receiver.wait_for(lambda e: e.get("type") == "retryable_failure" and e.get("failure_reason") == "client_unavailable")
            assert receiver.proc.poll() is None, "receive must NOT exit on -32001 overload during initialize"
            assert len(fake_codex.turn_params) == turns_before_s7

            # A fresh receiver and the original receiver must both survive either thread/read error.
            for mode, reason in (("overload_read", "client_unavailable"), ("unloaded_read", "session_unavailable")):
                fake_codex.set_state(mode=mode, thread_status="idle", resume_status=None)
                check_read = run_cli(
                    env,
                    ["callbacks", "check", *owner_flags, "--request", req6_id, "--client", "codex", "--codex-socket", str(codex_sock)],
                    expect_rc=3,
                )
                report_read = json.loads(check_read.stdout)
                assert not report_read["supported"] and report_read["reason"] == reason, report_read

                receiver_probe = ReceiverRunner(
                    env,
                    [
                        "callbacks",
                        "receive",
                        *owner_flags,
                        "--request",
                        req6_id,
                        "--client",
                        "codex",
                        "--codex-socket",
                        str(codex_sock),
                        "--cursor-file",
                        str(priv / f"cb6-{mode}.cursor.json"),
                        "--retry-interval",
                        "100ms",
                    ],
                )
                try:
                    chk_ev_read = receiver_probe.wait_for(lambda e: e.get("type") == "client_check")
                    assert chk_ev_read["failure_reason"] == reason, chk_ev_read
                    receiver_probe.wait_for(lambda e: e.get("type") == "stream_connected")
                    assert receiver_probe.proc.poll() is None, mode
                finally:
                    receiver_probe.stop()

                receiver.wait_for(lambda e: e.get("type") == "retryable_failure" and e.get("failure_reason") == reason)
                assert len(fake_codex.turn_params) == turns_before_s7

            # Recovery delivers the pending callback once without restarting the receiver.
            fake_codex.set_state(mode="normal", thread_status="idle", resume_status=None)
            acc_ov = receiver.wait_for(lambda e: e.get("type") == "accepted")
            assert acc_ov["conversation_id"] == thread_h
            time.sleep(0.25)
            assert len(fake_codex.turn_params) == turns_before_s7 + 1
            assert fake_codex.turn_params[-1]["threadId"] == thread_h
            receiver.stop()
            receiver = None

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
