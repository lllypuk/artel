"""Exercise end-to-end autonomous request events, agterm notify-only receiver, recovery, details, and metrics."""
from datetime import datetime, timezone
import http.client
import json
import os
from pathlib import Path
import re
import select
import signal
import socket
import sqlite3
import subprocess
import sys
import tempfile
import threading
import time
import uuid

ROOT = Path(__file__).resolve().parents[2]
BIN = ROOT / "build/bin"
AGENT = ROOT / "internal/acp/testdata/agent.py"

ALLOWED_CHILD_ENV_KEYS = {
    "PATH",
    "HOME",
    "XDG_DATA_HOME",
    "XDG_RUNTIME_DIR",
    "TMPDIR",
    "USER",
    "LOGNAME",
    "LANG",
    "LC_ALL",
    "LC_CTYPE",
}

SIGNAL_PATTERN = re.compile(
    r"^artel:(?:decision_requested|work_blocked|request_completed):[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$"
)


class LoopbackProxy:
    """Thread-safe loopback TCP/HTTP proxy supporting mid-stream drops and SSE replay injection."""

    def __init__(self, upstream_host, upstream_port):
        self._lock = threading.Lock()
        self._upstream = (upstream_host, upstream_port)
        self._stream_conns = []
        self._dup_frames = []
        self.duplicate_sent = threading.Event()
        self._active_socks = set()
        self._accept_count = 0
        self._closed = False
        self._sock = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
        self._sock.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
        self._sock.bind(("127.0.0.1", 0))
        self._sock.listen(64)
        self._sock.settimeout(0.2)
        self.port = self._sock.getsockname()[1]
        self.endpoint = f"http://127.0.0.1:{self.port}"
        self._accept_thread = threading.Thread(target=self._accept_loop, daemon=True)
        self._accept_thread.start()

    def set_upstream(self, host, port):
        with self._lock:
            self._upstream = (host, port)

    def arm_duplicate_sse_frame(self, raw_sse_bytes, count=1):
        with self._lock:
            self.duplicate_sent.clear()
            for _ in range(count):
                self._dup_frames.append(raw_sse_bytes)

    def drop_streams(self):
        with self._lock:
            conns = list(self._stream_conns)
            self._stream_conns.clear()
        for c_sock, u_sock in conns:
            self._shutdown_close(c_sock)
            self._shutdown_close(u_sock)

    def stream_count(self):
        with self._lock:
            return len(self._stream_conns)

    def accept_count(self):
        with self._lock:
            return self._accept_count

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
        try:
            sock.shutdown(socket.SHUT_RDWR)
        except OSError:
            pass
        try:
            sock.close()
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
            with self._lock:
                self._accept_count += 1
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
        is_stream = target.split("?", 1)[0] == "/acp/v1/stream"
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

    @staticmethod
    def _pump_client(client_sock, upstream_sock):
        try:
            while True:
                data = client_sock.recv(65536)
                if not data:
                    break
                upstream_sock.sendall(data)
        except OSError:
            pass
        finally:
            try:
                upstream_sock.shutdown(socket.SHUT_WR)
            except OSError:
                pass

    def _handle_client(self, client_sock):
        upstream_sock = None
        stream_pair = None
        try:
            req_head, req_rest = self._recv_until_headers(client_sock)
            if req_head is None:
                return
            with self._lock:
                if self._closed:
                    return
                up_host, up_port = self._upstream
            rewritten, is_stream = self._rewrite_request_headers(req_head, up_host, up_port)
            upstream_sock = socket.create_connection((up_host, up_port), timeout=5.0)
            upstream_sock.settimeout(None)
            if not self._track(upstream_sock):
                return
            upstream_sock.sendall(rewritten + req_rest)
            threading.Thread(target=self._pump_client, args=(client_sock, upstream_sock), daemon=True).start()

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
                        if b"\r\ntransfer-encoding: chunked" in resp_head.lower():
                            dup_wire = f"{len(dup):x}\r\n".encode("ascii") + dup + b"\r\n"
                        else:
                            dup_wire = dup
            client_sock.sendall(resp_head + dup_wire + resp_rest)
            if dup_wire:
                self.duplicate_sent.set()
            while True:
                data = upstream_sock.recv(65536)
                if not data:
                    break
                client_sock.sendall(data)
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
    """Manages a long-running NDJSON CLI subprocess and collects parsed stdout lines."""

    def __init__(self, args, env, name):
        self.name = name
        self._lock = threading.Lock()
        self._records = []
        self._stderr_lines = []
        self.proc = subprocess.Popen(
            args,
            env=env,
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

    def records(self):
        with self._lock:
            return list(self._records)

    def events(self):
        with self._lock:
            return [item[1] for item in self._records]

    def stderr_text(self):
        with self._lock:
            return "\n".join(self._stderr_lines)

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
            err = self.stderr_text()
            assert rc == 0, f"{self.name} exited with {rc}: {err}"


class NotificationsAcceptance:
    def __init__(self, root):
        self.root = root
        self.repo = root / "repo"
        self.token = root / "private/owner.token"
        self.config = root / "private/acp.json"
        self.invocation_log = root / "adapter-invocations.jsonl"
        self.agterm_bin = root / "bin/fake-agtermctl"
        self.agterm_sock = root / "tmp/agterm.sock"
        self.agterm_rules = root / "private/fake-agterm-rules.json"
        self.agterm_lock = root / "private/fake-agterm.lock"
        self.agterm_log = root / "fake-agterm-log.jsonl"
        self.watch_cursor = root / "private/watch.cursor.json"
        self.receive_cursor = root / "private/receive.cursor.json"
        for name in ("repo", "private", "owner-home", "coordinator", "developer", "tmp", "bin"):
            (root / name).mkdir(mode=0o700)
        self.env = {
            "PATH": "/usr/bin:/bin",
            "HOME": str(root / "owner-home"),
            "TMPDIR": str(root / "tmp"),
            "GIT_CONFIG_NOSYSTEM": "1",
        }
        self.git("init", "-q")
        (self.repo / "README.txt").write_text("base\n", encoding="utf-8")
        self.git("add", "README.txt")
        self.git("-c", "user.name=Owner", "-c", "user.email=owner@example.invalid", "commit", "-qm", "base")
        self.base_head = self.git("rev-parse", "HEAD").strip()
        self.base_branch = self.git("symbolic-ref", "--short", "HEAD").strip()
        self.proxy = None
        self.daemon_proc = None
        self.watch_proc = None
        self.watch_history = []
        self.watch_stderr_history = []
        self.receive_proc = None
        self.receive_history = []
        self.receive_stderr_history = []
        self.ambient_agterm_session_id = str(uuid.uuid4())
        self.ambient_agterm_socket = root / "tmp/ambient.sock"

    def git(self, *args):
        return subprocess.check_output(["git", *args], cwd=self.repo, env=self.env, text=True, timeout=5)

    def write_fake_agterm(self):
        script = f"""#!{sys.executable}
import fcntl
import json
import os
import sys
import time
from pathlib import Path

assert len(sys.argv) == 9, sys.argv
assert sys.argv[1] == "notify", sys.argv
assert sys.argv[3] == "--title" and sys.argv[4] == "Artel", sys.argv
assert sys.argv[5] == "--target", sys.argv
assert sys.argv[7] == "--socket" and sys.argv[8] == {repr(str(self.agterm_sock))}, sys.argv
signal_body = sys.argv[2]
session_id = sys.argv[6]
env_map = dict(os.environ)
env_keys = sorted(env_map.keys())

rules_path = Path({repr(str(self.agterm_rules))})
lock_path = Path({repr(str(self.agterm_lock))})
log_path = Path({repr(str(self.agterm_log))})

with open(lock_path, "a+", encoding="utf-8") as lockf:
    fcntl.flock(lockf.fileno(), fcntl.LOCK_EX)
    rules = json.loads(rules_path.read_text(encoding="utf-8")) if rules_path.exists() else {{}}
    queue = rules.get(session_id, [])
    action = queue.pop(0) if queue else {{"mode": "ok"}}
    rules[session_id] = queue
    tmp = rules_path.with_suffix(".tmp")
    tmp.write_text(json.dumps(rules), encoding="utf-8")
    os.replace(tmp, rules_path)

mode = action["mode"]


def append_log(exit_code):
    entry = {{
        "argv": sys.argv[1:],
        "session_id": session_id,
        "signal": signal_body,
        "mode": mode,
        "exit_code": exit_code,
        "env_keys": env_keys,
        "env": env_map,
    }}
    with open(lock_path, "a+", encoding="utf-8") as lockf:
        fcntl.flock(lockf.fileno(), fcntl.LOCK_EX)
        with open(log_path, "a", encoding="utf-8") as out:
            out.write(json.dumps(entry) + "\\n")


if mode == "ok":
    append_log(0)
    sys.stdout.write("ok\\n")
    sys.exit(0)
if mode == "busy":
    append_log(1)
    sys.stderr.write(f"session {{session_id}} is busy\\n")
    sys.exit(1)
if mode == "hold":
    append_log(1)
    Path(action["entered_file"]).touch()
    deadline = time.monotonic() + 15.0
    release = Path(action["release_file"])
    while time.monotonic() < deadline and not release.exists():
        time.sleep(0.02)
    sys.stderr.write("aborted\\n")
    sys.exit(1)
if mode == "ambiguous":
    append_log(2)
    sys.stderr.write("partial write\\nunexpected failure\\n")
    sys.exit(2)
raise SystemExit(f"unknown fake-agtermctl mode: {{mode}}")
"""
        self.agterm_bin.write_text(script, encoding="utf-8")
        self.agterm_bin.chmod(0o700)

    def set_agterm_rules(self, session_id, actions):
        with open(self.agterm_lock, "a+", encoding="utf-8") as lockf:
            fcntl_mod = __import__("fcntl")
            fcntl_mod.flock(lockf.fileno(), fcntl_mod.LOCK_EX)
            rules = json.loads(self.agterm_rules.read_text(encoding="utf-8")) if self.agterm_rules.exists() else {}
            rules[session_id] = list(actions)
            tmp = self.agterm_rules.with_suffix(".tmp")
            tmp.write_text(json.dumps(rules), encoding="utf-8")
            os.replace(tmp, self.agterm_rules)

    def read_agterm_log(self):
        if not self.agterm_log.exists():
            return []
        entries = []
        with open(self.agterm_lock, "a+", encoding="utf-8") as lockf:
            fcntl_mod = __import__("fcntl")
            fcntl_mod.flock(lockf.fileno(), fcntl_mod.LOCK_EX)
            lines = self.agterm_log.read_text(encoding="utf-8").splitlines()
        for line in lines:
            if line.strip():
                entries.append(json.loads(line))
        return entries

    def read_invocations(self):
        if not self.invocation_log.exists():
            return []
        return [json.loads(line) for line in self.invocation_log.read_text(encoding="utf-8").splitlines() if line.strip()]

    def start_daemon(self, configured=True):
        args = [
            BIN / "arteld",
            "--listen", "127.0.0.1:0",
            "--data-dir", self.root / "db",
            "--token-file", self.token,
        ]
        if configured:
            args.extend(["--acp-config", self.config])
        proc = subprocess.Popen(
            args,
            cwd=self.root,
            env=self.env,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
        )
        try:
            assert select.select([proc.stdout], [], [], 10)[0], "daemon startup timed out"
            line = proc.stdout.readline().strip()
            match = re.fullmatch(r"arteld: listening (127\.0\.0\.1):([0-9]+)", line)
            assert match, (line, proc.stderr.read() if proc.poll() is not None else "")
            return proc, match[1], int(match[2])
        except Exception:
            self.stop_daemon(proc)
            raise

    @staticmethod
    def stop_daemon(proc):
        if proc is None:
            return
        if proc.poll() is None:
            proc.terminate()
            try:
                proc.wait(timeout=10)
            except subprocess.TimeoutExpired:
                proc.kill()
                proc.wait(timeout=5)
        for pipe in (proc.stdout, proc.stderr):
            if pipe is not None:
                try:
                    pipe.close()
                except OSError:
                    pass

    def bootstrap(self):
        self.write_fake_agterm()
        proc, host, port = self.start_daemon(configured=False)
        try:
            conn = http.client.HTTPConnection(f"{host}:{port}", timeout=5)
            try:
                conn.request(
                    "POST",
                    "/v1/projects",
                    json.dumps({"name": "Notifications ACP pilot", "root_path": str(self.repo)}),
                    {
                        "Authorization": "Bearer " + self.token.read_text(encoding="utf-8").strip(),
                        "Idempotency-Key": str(uuid.uuid4()),
                        "Content-Type": "application/json",
                    },
                )
                resp = conn.getresponse()
                assert resp.status == 201, resp.status
                self.project = json.load(resp)["id"]
            finally:
                conn.close()
        finally:
            self.stop_daemon(proc)
        command = [sys.executable, "-B", str(AGENT), "notify-e2e", str(self.invocation_log)]
        profiles = {
            role: {"command": command, "home": str(self.root / role), "model": model}
            for role, model in (("coordinator", "gpt-6.2-astra"), ("developer", "gemini-pro-orchestrator-neon"))
        }
        profiles["coordinator"]["level"] = {"id": "reasoning_effort", "value": "high"}
        self.config.write_text(json.dumps({"artelctl": str(BIN / "artelctl"), "projects": {self.project: profiles}}), encoding="utf-8")
        self.config.chmod(0o600)

    def req_cli_text(self, command, *args):
        return subprocess.check_output(
            [BIN / "artelctl", "requests", command, "--endpoint", self.proxy.endpoint, "--token-file", self.token, *args],
            env=self.env,
            text=True,
            encoding="utf-8",
            timeout=10,
        )

    def notif_cli_text(self, command, *args):
        return subprocess.check_output(
            [BIN / "artelctl", "notifications", command, "--endpoint", self.proxy.endpoint, "--token-file", self.token, *args],
            env=self.env,
            text=True,
            encoding="utf-8",
            timeout=10,
        )

    def req_cli(self, command, *args):
        out = subprocess.check_output(
            [BIN / "artelctl", "requests", command, "--endpoint", self.proxy.endpoint, "--token-file", self.token, *args],
            env=self.env,
            text=True,
            timeout=10,
        )
        return json.loads(out)

    def notif_cli(self, command, *args):
        out = subprocess.check_output(
            [BIN / "artelctl", "notifications", command, "--endpoint", self.proxy.endpoint, "--token-file", self.token, *args],
            env=self.env,
            text=True,
            timeout=10,
        )
        return json.loads(out)

    def stats_cli(self, subcommand, *args):
        out = subprocess.check_output(
            [BIN / "artelctl", "stats", subcommand, "--endpoint", self.proxy.endpoint, "--token-file", self.token, *args],
            env=self.env,
            text=True,
            timeout=10,
        )
        return json.loads(out)

    def snapshot_cli(self):
        out = subprocess.check_output(
            [BIN / "artelctl", "snapshot", "--json", "--endpoint", self.proxy.endpoint, "--token-file", self.token],
            env=self.env,
            text=True,
            timeout=10,
        )
        return json.loads(out)

    def http_status(self, method, path, token, participant=None):
        conn = http.client.HTTPConnection("127.0.0.1", self.proxy.port, timeout=5)
        headers = {"Authorization": "Bearer " + token}
        if participant is not None:
            headers["X-Artel-Participant"] = participant
        try:
            conn.request(method, path, None, headers)
            resp = conn.getresponse()
            resp.read()
            return resp.status
        finally:
            conn.close()

    @staticmethod
    def wait_until(label, predicate, timeout=20.0):
        deadline = time.monotonic() + timeout
        while time.monotonic() < deadline:
            value = predicate()
            if value:
                return value
            time.sleep(0.03)
        raise AssertionError(f"timed out waiting for {label}")

    def start_watch(self):
        assert self.watch_proc is None
        self.watch_proc = NdjsonProcess(
            [
                BIN / "artelctl", "requests", "watch",
                "--endpoint", self.proxy.endpoint,
                "--token-file", self.token,
                "--project", self.project,
                "--cursor-file", self.watch_cursor,
            ],
            env=self.env,
            name="requests watch",
        )

    def stop_watch(self, check_rc=True):
        if self.watch_proc is not None:
            self.watch_proc.stop(check_rc=check_rc)
            self.watch_history.extend(self.watch_proc.records())
            err = self.watch_proc.stderr_text()
            if err:
                self.watch_stderr_history.append(err)
            self.watch_proc = None

    def all_watch_records(self):
        current = self.watch_proc.records() if self.watch_proc is not None else []
        return self.watch_history + current

    def all_watch_events(self):
        return [ev for _, ev in self.all_watch_records()]

    def all_watch_stderr(self):
        parts = list(self.watch_stderr_history)
        if self.watch_proc is not None:
            err = self.watch_proc.stderr_text()
            if err:
                parts.append(err)
        return "\n".join(parts)

    def start_receive(self, receiver_id="e2e-receiver"):
        assert self.receive_proc is None
        recv_env = dict(
            self.env,
            ARTEL_SECRET_CANARY="do-not-leak",
            AGTERM_SESSION_ID=self.ambient_agterm_session_id,
            AGTERM_SOCKET=str(self.ambient_agterm_socket),
            ARBITRARY_SECRET_CANARY="do-not-leak",
        )
        self.receive_proc = NdjsonProcess(
            [
                BIN / "artelctl", "notifications", "receive",
                "--endpoint", self.proxy.endpoint,
                "--token-file", self.token,
                "--project", self.project,
                "--cursor-file", self.receive_cursor,
                "--receiver-id", receiver_id,
                "--client", "agterm",
                "--agterm-bin", self.agterm_bin,
                "--agterm-socket", self.agterm_sock,
                "--notify-timeout", "15s",
                "--retry-interval", "100ms",
            ],
            env=recv_env,
            name="notifications receive",
        )

    def stop_receive(self, check_rc=True):
        if self.receive_proc is not None:
            self.receive_proc.stop(check_rc=check_rc)
            self.receive_history.extend(self.receive_proc.records())
            err = self.receive_proc.stderr_text()
            if err:
                self.receive_stderr_history.append(err)
            self.receive_proc = None

    def all_receive_records(self):
        current = self.receive_proc.records() if self.receive_proc is not None else []
        return self.receive_history + current

    def all_receive_events(self):
        return [ev for _, ev in self.all_receive_records()]

    def all_receive_stderr(self):
        parts = list(self.receive_stderr_history)
        if self.receive_proc is not None:
            err = self.receive_proc.stderr_text()
            if err:
                parts.append(err)
        return "\n".join(parts)

    def agterm_entries_for(self, session_id, signal=None, kind=None, exit_code=None):
        result = []
        canaries = ("do-not-leak", self.ambient_agterm_session_id, str(self.ambient_agterm_socket))
        for entry in self.read_agterm_log():
            assert set(entry["env_keys"]).issubset(ALLOWED_CHILD_ENV_KEYS), entry
            assert not any(k.startswith(("ARTEL_", "AGTERM_")) for k in entry["env_keys"]), entry
            for key, val in entry["env"].items():
                for canary in canaries:
                    assert canary not in val, (key, canary, entry)
            assert SIGNAL_PATTERN.fullmatch(entry["signal"]), entry
            assert entry["argv"] == [
                "notify", entry["signal"], "--title", "Artel", "--target", entry["session_id"],
                "--socket", str(self.agterm_sock),
            ], entry
            if entry["session_id"] != session_id:
                continue
            if signal is not None and entry["signal"] != signal:
                continue
            if kind is not None and not entry["signal"].startswith(f"artel:{kind}:"):
                continue
            if exit_code is not None and entry["exit_code"] != exit_code:
                continue
            result.append(entry)
        return result

    def scenario_a_happy_path_and_sse_dedup(self):
        self.start_watch()
        self.start_receive("recv-a")
        self.wait_until(
            "initial stream_connected",
            lambda: sum(1 for ev in self.receive_proc.events() if ev.get("type") == "stream_connected") >= 1,
        )

        session_a = str(uuid.uuid4())
        req_a = self.req_cli("create", "--project", self.project, "--goal", "Notify happy path")["id"]

        # Reject legacy codex client, legacy receive flags, implicit ambient env selection, and non-UUID session selectors cleanly.
        bad_env = dict(
            self.env,
            AGTERM_SESSION_ID=self.ambient_agterm_session_id,
            AGTERM_SOCKET=str(self.ambient_agterm_socket),
        )
        for bad_args in (
            ["bind", "--request", req_a, "--client", "codex", "--session", session_a],
            ["bind", "--request", req_a, "--client", "agterm"],
            ["bind", "--request", req_a, "--client", "agterm", "--session", "active"],
            ["bind", "--request", req_a, "--client", "agterm", "--session", session_a[:8]],
            ["receive", "--client", "codex"],
            ["receive", "--codex-bin", "/bin/true"],
            ["receive", "--resume"],
            ["receive", "--window"],
        ):
            res = subprocess.run(
                [BIN / "artelctl", "notifications", *bad_args, "--endpoint", self.proxy.endpoint, "--token-file", self.token],
                env=bad_env,
                capture_output=True,
                text=True,
                timeout=5,
            )
            assert res.returncode == 2, (bad_args, res.returncode, res.stderr)

        # Canonicalize uppercase agterm UUID to lowercase on explicit bind.
        binding = self.notif_cli("bind", "--request", req_a, "--client", "agterm", "--session", session_a.upper())
        assert binding["client"] == "agterm" and binding["session_id"] == session_a
        assert binding["delivery_mode"] == "notify_only" and binding["status"] == "active"
        read_binding = self.notif_cli("binding", "--request", req_a)
        assert read_binding["id"] == binding["id"]

        decisions = self.wait_until("REQ_A decision", lambda: self.req_cli("decisions", "--request", req_a)["items"])
        dec_a = decisions[0]["id"]

        notif_a = self.wait_until(
            "REQ_A notification queued state",
            lambda: (
                lambda items: items[0] if len(items) == 1 and items[0]["state"] == "queued" else None
            )(self.notif_cli("list", "--request", req_a)["notifications"]),
        )
        sig_dec_a = f"artel:decision_requested:{notif_a['id']}"
        self.wait_until(
            "DEC_A opaque signal delivered via agtermctl notify",
            lambda: self.agterm_entries_for(session_a, signal=sig_dec_a, exit_code=0),
        )
        watch_rec = self.wait_until(
            "watch decision_requested for REQ_A",
            lambda: next(
                ((raw, ev) for raw, ev in self.watch_proc.records()
                 if ev["request_id"] == req_a and ev["kind"] == "decision_requested"),
                None,
            ),
        )
        raw_dec_event, dec_event = watch_rec
        self.wait_until(
            "both cursor files saved at decision_requested seq",
            lambda: (
                self.watch_cursor.exists()
                and self.receive_cursor.exists()
                and json.loads(self.watch_cursor.read_text(encoding="utf-8"))["last_seq"] >= dec_event["seq"]
                and json.loads(self.receive_cursor.read_text(encoding="utf-8"))["last_seq"] >= dec_event["seq"]
            ),
        )

        # Inject mid-stream disconnect + duplicate SSE frame replay on both SSE streams.
        dup_frame = f"id: {dec_event['seq']}\nevent: {dec_event['kind']}\ndata: {raw_dec_event}\n\n".encode("utf-8")
        self.proxy.arm_duplicate_sse_frame(dup_frame, count=2)
        self.proxy.drop_streams()
        self.wait_until(
            "receiver reconnected after stream drop",
            lambda: sum(1 for ev in self.receive_proc.events() if ev.get("type") == "stream_connected") >= 2,
        )
        time.sleep(0.15)
        dec_calls = self.agterm_entries_for(session_a, signal=sig_dec_a)
        assert len(dec_calls) == 1, dec_calls
        assert dec_calls[0]["argv"] == [
            "notify", sig_dec_a, "--title", "Artel", "--target", session_a, "--socket", str(self.agterm_sock),
        ], dec_calls[0]
        for secret in ("greeting-format", "Choose output format?", "compact", "verbose", req_a, dec_a):
            assert secret not in sig_dec_a, (secret, sig_dec_a)

        watch_dec_events = [ev for ev in self.watch_proc.events() if ev["request_id"] == req_a and ev["kind"] == "decision_requested"]
        assert len(watch_dec_events) == 1, watch_dec_events

        assert notif_a["state"] == "queued" and notif_a["confirmed_at"] is None, notif_a
        details_a = self.notif_cli("details", "--notification", notif_a["id"])
        assert details_a["notification"]["id"] == notif_a["id"], details_a
        assert details_a["request"]["id"] == req_a, details_a
        assert details_a["decision"]["id"] == dec_a, details_a
        assert details_a["decision"]["scope"] == "greeting-format", details_a
        assert details_a["decision"]["question"] == "Choose output format?", details_a
        assert details_a["decision"]["options"] == ["compact", "verbose"], details_a
        assert details_a["decision"]["recommendation"] == "compact", details_a
        assert details_a["commands"]["confirm"] == f"artelctl notifications confirm --notification {notif_a['id']} --expected-version {notif_a['version']}", details_a
        assert details_a["commands"]["answer_decision"] == f"artelctl requests answer --request {req_a} --decision {dec_a} --choice <EXACT_OPTION_TEXT>", details_a

        pre_confirm_stats = self.stats_cli("request", "--request", req_a)
        assert pre_confirm_stats["decision_delivery"]["queued_unconfirmed"] == 1
        assert pre_confirm_stats["decision_delivery"]["confirmed_decisions"] == 0
        assert pre_confirm_stats["decision_delivery"]["time_to_confirmation"]["total_ms"] is None
        assert pre_confirm_stats["decision_delivery"]["confirmation_to_answer"]["total_ms"] is None
        assert pre_confirm_stats["waits"]["owner_decision_wait_ms"] >= 0

        time.sleep(0.02)
        confirmed = self.notif_cli("confirm", "--notification", notif_a["id"], "--expected-version", str(notif_a["version"]))
        assert confirmed["state"] == "confirmed" and confirmed["confirmed_at"] is not None, confirmed
        time.sleep(0.05)
        pre_ans_a = [e for e in self.read_invocations() if e["event"] == "prompt" and e["request_id"] == req_a]
        assert sum(1 for e in pre_ans_a if e["role"] == "coordinator") == 1, pre_ans_a
        assert sum(1 for e in pre_ans_a if e["role"] != "coordinator") == 0, pre_ans_a
        time.sleep(0.02)
        self.req_cli("answer", "--request", req_a, "--decision", dec_a, "--choice", "compact")

        done_req_a = self.wait_until(
            "REQ_A done",
            lambda: (lambda r: r if r["state"] == "done" else None)(self.req_cli("show", "--request", req_a)),
        )
        rev_a = done_req_a["result"]["revision"]
        comp_notif_a = self.wait_until(
            "REQ_A request_completed queued",
            lambda: (
                lambda items: items[0] if len(items) == 1 and items[0]["state"] == "queued" else None
            )(self.notif_cli("list", "--request", req_a, "--kind", "request_completed")["notifications"]),
        )
        sig_comp_a = f"artel:request_completed:{comp_notif_a['id']}"
        self.wait_until(
            "REQ_A request_completed delivered",
            lambda: self.agterm_entries_for(session_a, signal=sig_comp_a, exit_code=0),
        )
        self.wait_until(
            "REQ_A request_completed in watch",
            lambda: any(ev["request_id"] == req_a and ev["kind"] == "request_completed" for ev in self.watch_proc.events()),
        )
        time.sleep(0.15)

        completed_calls = self.agterm_entries_for(session_a, signal=sig_comp_a)
        assert len(completed_calls) == 1, completed_calls
        assert "SECRET-VERIFICATION-PROSE-DO-NOT-LEAK" not in sig_comp_a
        assert "SECRET-SUMMARY-PROSE-DO-NOT-LEAK" not in sig_comp_a
        assert rev_a not in sig_comp_a
        comp_details_a = self.notif_cli("details", "--notification", comp_notif_a["id"])
        assert comp_details_a["delivery_boundary"] == "local_git_revision_only", comp_details_a
        assert comp_details_a["outcome"]["result"]["revision"] == rev_a, comp_details_a
        assert comp_details_a["outcome"]["result"]["summary"] == "SECRET-SUMMARY-PROSE-DO-NOT-LEAK", comp_details_a

        watch_a = [ev for ev in self.watch_proc.events() if ev["request_id"] == req_a]
        assert [ev["kind"] for ev in watch_a] == [
            "decision_requested", "decision_answered", "card_done", "request_completed",
        ], watch_a
        raw_watch_a = "\n".join(raw for raw, ev in self.watch_proc.records() if ev["request_id"] == req_a)
        for secret_text in (
            "Choose output format?", "compact", "verbose",
            "SECRET-VERIFICATION-PROSE-DO-NOT-LEAK", "SECRET-SUMMARY-PROSE-DO-NOT-LEAK",
        ):
            assert secret_text not in raw_watch_a, (secret_text, raw_watch_a)

        inv_a = [e for e in self.read_invocations() if e["event"] == "prompt" and e["request_id"] == req_a]
        coord_a = [e for e in inv_a if e["role"] == "coordinator"]
        dev_a = [e for e in inv_a if e["role"] != "coordinator"]
        assert len(coord_a) == 3, coord_a
        assert len(dev_a) == 1, dev_a

        post_stats = self.stats_cli("request", "--request", req_a)
        dd_a = post_stats["decision_delivery"]
        assert dd_a["total_decisions"] == 1
        assert dd_a["confirmed_decisions"] == 1
        assert dd_a["unconfirmed_decisions"] == 0
        assert dd_a["time_to_confirmation"]["known_count"] == 1
        assert dd_a["time_to_confirmation"]["total_ms"] >= 0
        assert dd_a["confirmation_to_answer"]["known_count"] == 1
        assert dd_a["confirmation_to_answer"]["total_ms"] >= 0
        assert post_stats["waits"]["owner_decision_wait_ms"] >= 0
        return req_a, notif_a["id"]

    def scenario_b_backoff_restart_unknown_block_and_recovery(self):
        session_b = str(uuid.uuid4())
        entered_file = self.root / "tmp/agterm-hold-entered"
        release_file = self.root / "tmp/agterm-hold-release"
        self.set_agterm_rules(
            session_b,
            [
                {"mode": "busy"},
                {"mode": "hold", "entered_file": str(entered_file), "release_file": str(release_file)},
            ],
        )

        req_b = self.req_cli("create", "--project", self.project, "--goal", "Notify block and recovery")["id"]
        self.notif_cli("bind", "--request", req_b, "--client", "agterm", "--session", session_b)
        decisions = self.wait_until("REQ_B decision", lambda: self.req_cli("decisions", "--request", req_b)["items"])
        dec_b = decisions[0]["id"]

        self.wait_until(
            "REQ_B turn 1 finished and hold started while delivering",
            lambda: (
                entered_file.exists()
                and len(self.agterm_entries_for(session_b)) == 2
                and any(ev["request_id"] == req_b and ev["kind"] == "decision_requested" for ev in self.watch_proc.events())
                and self.stats_cli("request", "--request", req_b)["live"]["counts"]["running_assignments"] == 0
                and self.stats_cli("request", "--request", req_b)["live"]["counts"]["waiting_for_owner_decisions"] == 1
                and (
                    lambda items: len(items) == 1 and items[0]["state"] == "delivering"
                )(self.notif_cli("list", "--request", req_b)["notifications"])
            ),
        )
        b_req_ev = next(ev for ev in self.watch_proc.events() if ev["request_id"] == req_b and ev["kind"] == "decision_requested")
        self.wait_until(
            "watch cursor saved REQ_B decision_requested before SIGKILL",
            lambda: json.loads(self.watch_cursor.read_text(encoding="utf-8"))["last_seq"] >= b_req_ev["seq"],
        )
        notif_b = self.notif_cli("list", "--request", req_b)["notifications"][0]
        sig_dec_b = f"artel:decision_requested:{notif_b['id']}"

        # Kill daemon while notification is delivering, release child and stop old clients before restart.
        self.daemon_proc.kill()
        self.daemon_proc.wait(timeout=5)
        self.stop_daemon(self.daemon_proc)
        self.daemon_proc = None
        release_file.touch()
        self.stop_receive()
        self.stop_watch()

        self.daemon_proc, host, port = self.start_daemon(configured=True)
        self.proxy.set_upstream(host, port)

        show_b = self.notif_cli("show", "--notification", notif_b["id"])
        assert show_b["notification"]["state"] == "unknown", show_b
        assert show_b["notification"]["unknown_reason"] == "daemon_restart", show_b
        assert show_b["notification"]["attempt_count"] == 2, show_b
        assert show_b["attempts"][0]["state"] == "retryable_failure"
        assert show_b["attempts"][0]["failure_reason"] == "session_busy"
        assert show_b["attempts"][1]["state"] == "unknown"
        assert show_b["attempts"][1]["unknown_reason"] == "daemon_restart"
        assert show_b["recovery"]["state"] == "unknown"
        assert show_b["recovery"]["reason"] == "daemon_restart"
        assert "agtermctl notify" in show_b["recovery"]["warning"], show_b
        assert any("resolve" in step for step in show_b["recovery"]["steps"])
        details_b = self.notif_cli("details", "--notification", notif_b["id"])
        assert details_b["notification"]["id"] == notif_b["id"], details_b
        assert details_b["recovery"]["state"] == "unknown" and details_b["recovery"]["reason"] == "daemon_restart", details_b
        assert details_b["decision"]["question"] == "Pick retry strategy?", details_b
        assert details_b["decision"]["options"] == ["bounded", "manual"], details_b
        assert details_b["decision"]["recommendation"] == "bounded", details_b

        unk_stats = self.stats_cli("request", "--request", req_b)
        assert unk_stats["decision_delivery"]["unknown_outcome"] == 1
        assert unk_stats["decision_delivery"]["confirmed_decisions"] == 0
        assert unk_stats["decision_delivery"]["time_to_confirmation"]["total_ms"] is None

        # Restart watch and receive with the exact saved cursor files.
        self.start_watch()
        self.start_receive("recv-b")
        self.wait_until(
            "recovery_required surfaced after restart",
            lambda: any(
                ev.get("type") == "recovery_required" and ev.get("notification_id") == notif_b["id"]
                for ev in self.receive_proc.events()
            ),
        )
        time.sleep(0.25)
        assert len(self.agterm_entries_for(session_b)) == 2

        # Next attempt hits ambiguous exit -> enters unknown without blind auto-retry.
        self.set_agterm_rules(session_b, [{"mode": "ambiguous"}])
        self.notif_cli(
            "resolve",
            "--notification", notif_b["id"],
            "--action", "pending",
            "--expected-version", str(show_b["notification"]["version"]),
        )
        ambig = self.wait_until(
            "NOTIF_B ambiguous_exit unknown",
            lambda: (
                lambda d: d if d["notification"]["state"] == "unknown" and d["notification"]["attempt_count"] == 3 else None
            )(self.notif_cli("show", "--notification", notif_b["id"])),
        )
        assert ambig["notification"]["unknown_reason"] == "ambiguous_exit", ambig
        time.sleep(0.35)
        assert len(self.agterm_entries_for(session_b)) == 3

        # Explicit resolve to pending succeeds once without extra delivery.
        self.set_agterm_rules(session_b, [{"mode": "ok"}])
        self.notif_cli(
            "resolve",
            "--notification", notif_b["id"],
            "--action", "pending",
            "--expected-version", str(ambig["notification"]["version"]),
        )
        queued_b = self.wait_until(
            "NOTIF_B queued on 4th attempt",
            lambda: (
                lambda d: d if d["notification"]["state"] == "queued" and d["notification"]["attempt_count"] == 4 else None
            )(self.notif_cli("show", "--notification", notif_b["id"])),
        )
        dec_ok = self.agterm_entries_for(session_b, signal=sig_dec_b, exit_code=0)
        assert len(dec_ok) == 1, dec_ok

        self.notif_cli(
            "confirm",
            "--notification", notif_b["id"],
            "--expected-version", str(queued_b["notification"]["version"]),
        )
        time.sleep(0.05)
        pre_ans_b = [e for e in self.read_invocations() if e["event"] == "prompt" and e["request_id"] == req_b]
        assert sum(1 for e in pre_ans_b if e["role"] == "coordinator") == 1, pre_ans_b
        assert sum(1 for e in pre_ans_b if e["role"] != "coordinator") == 0, pre_ans_b
        time.sleep(0.02)
        self.req_cli("answer", "--request", req_b, "--decision", dec_b, "--choice", "bounded")

        # Coordinator turn 2 intentionally ends without handoff -> work_blocked notification + event.
        blk_notif_b = self.wait_until(
            "REQ_B work_blocked queued",
            lambda: (
                lambda items: items[0] if len(items) == 1 and items[0]["state"] == "queued" else None
            )(self.notif_cli("list", "--request", req_b, "--kind", "work_blocked")["notifications"]),
        )
        sig_blk_b = f"artel:work_blocked:{blk_notif_b['id']}"
        self.wait_until(
            "REQ_B work_blocked delivered via agtermctl",
            lambda: self.agterm_entries_for(session_b, signal=sig_blk_b, exit_code=0),
        )
        self.wait_until(
            "REQ_B work_blocked in watch",
            lambda: any(ev["request_id"] == req_b and ev["kind"] == "work_blocked" for ev in self.watch_proc.events()),
        )
        block_calls = self.agterm_entries_for(session_b, signal=sig_blk_b)
        assert len(block_calls) == 1, block_calls
        assert "turn ended without a recorded handoff" not in sig_blk_b
        blk_details = self.notif_cli("details", "--notification", blk_notif_b["id"])
        assert blk_details["notification"]["block_source"] == "acp"
        assert blk_details["notification"]["participant"] == "coordinator"
        assert blk_details["commands"]["request_channel"] == f"artelctl requests channel --request {req_b}"

        # Unblock coordinator via owner channel message -> finishes request cleanly.
        self.req_cli("message", "--request", req_b, "--recipient", "coordinator", "--text", "Resume and finish")
        self.wait_until(
            "REQ_B done",
            lambda: (lambda r: r if r["state"] == "done" else None)(self.req_cli("show", "--request", req_b)),
        )
        comp_notif_b = self.wait_until(
            "REQ_B request_completed queued",
            lambda: (
                lambda items: items[0] if len(items) == 1 and items[0]["state"] == "queued" else None
            )(self.notif_cli("list", "--request", req_b, "--kind", "request_completed")["notifications"]),
        )
        sig_comp_b = f"artel:request_completed:{comp_notif_b['id']}"
        self.wait_until(
            "REQ_B request_completed delivered",
            lambda: self.agterm_entries_for(session_b, signal=sig_comp_b, exit_code=0),
        )
        self.wait_until(
            "REQ_B request_completed in watch",
            lambda: any(ev["request_id"] == req_b and ev["kind"] == "request_completed" for ev in self.watch_proc.events()),
        )
        time.sleep(0.15)
        comp_b = self.agterm_entries_for(session_b, signal=sig_comp_b)
        assert len(comp_b) == 1, comp_b
        watch_b_post = [ev for ev in self.watch_proc.events() if ev["request_id"] == req_b]
        assert [ev["kind"] for ev in watch_b_post] == [
            "decision_answered", "work_blocked", "card_done", "request_completed",
        ], watch_b_post
        watch_b_all = [ev for ev in self.all_watch_events() if ev["request_id"] == req_b]
        assert [ev["kind"] for ev in watch_b_all] == [
            "decision_requested", "decision_answered", "work_blocked", "card_done", "request_completed",
        ], watch_b_all

    def scenario_c_answered_before_delivery_and_late_bindings(self):
        self.stop_receive()
        session_c = str(uuid.uuid4())

        # C1: Answer before delivery -> superseded without invoking agtermctl; late receiver delivers completion.
        req_c1 = self.req_cli("create", "--project", self.project, "--goal", "Notify answered before delivery")["id"]
        self.notif_cli("bind", "--request", req_c1, "--client", "agterm", "--session", session_c)
        dec_c1 = self.wait_until("REQ_C1 decision", lambda: self.req_cli("decisions", "--request", req_c1)["items"])[0]["id"]
        notif_c1 = self.wait_until(
            "REQ_C1 pending notification",
            lambda: (lambda items: items[0] if items else None)(self.notif_cli("list", "--request", req_c1)["notifications"]),
        )
        assert notif_c1["state"] == "pending"
        self.req_cli("answer", "--request", req_c1, "--decision", dec_c1, "--choice", "yes")
        sup = self.notif_cli("show", "--notification", notif_c1["id"])["notification"]
        assert sup["state"] == "superseded" and sup["superseded_reason"] == "decision_answered", sup
        self.wait_until(
            "REQ_C1 done",
            lambda: (lambda r: r if r["state"] == "done" else None)(self.req_cli("show", "--request", req_c1)),
        )

        self.start_receive("recv-c1")
        comp_notif_c1 = self.wait_until(
            "REQ_C1 request_completed queued",
            lambda: (
                lambda items: items[0] if len(items) == 1 and items[0]["state"] == "queued" else None
            )(self.notif_cli("list", "--request", req_c1, "--kind", "request_completed")["notifications"]),
        )
        sig_comp_c1 = f"artel:request_completed:{comp_notif_c1['id']}"
        self.wait_until(
            "REQ_C1 request_completed delivered",
            lambda: self.agterm_entries_for(session_c, signal=sig_comp_c1, exit_code=0),
        )
        time.sleep(0.15)
        assert self.agterm_entries_for(session_c, signal=f"artel:decision_requested:{notif_c1['id']}") == []
        c1_calls = self.agterm_entries_for(session_c, kind="request_completed")
        assert len(c1_calls) == 1 and c1_calls[0]["signal"] == sig_comp_c1, c1_calls
        c1_stats = self.stats_cli("request", "--request", req_c1)
        assert c1_stats["decision_delivery"]["total_decisions"] == 1
        assert c1_stats["decision_delivery"]["confirmed_decisions"] == 0
        assert c1_stats["decision_delivery"]["answered_before_confirmation"] == 1
        assert c1_stats["decision_delivery"]["time_to_confirmation"]["total_ms"] is None
        assert c1_stats["decision_delivery"]["confirmation_to_answer"]["total_ms"] is None
        assert c1_stats["waits"]["owner_decision_wait_ms"] >= 0

        # C2: Late bind to open decision + late receiver start -> delivers once, single resume turn.
        self.stop_receive()
        req_c2 = self.req_cli("create", "--project", self.project, "--goal", "Notify late bind open")["id"]
        dec_c2 = self.wait_until("REQ_C2 decision", lambda: self.req_cli("decisions", "--request", req_c2)["items"])[0]["id"]
        self.wait_until(
            "REQ_C2 coordinator turn settled",
            lambda: self.stats_cli("request", "--request", req_c2)["effort"]["coordinator"]["open_turns"] == 0,
        )
        unbound_stats = self.stats_cli("request", "--request", req_c2)
        assert unbound_stats["decision_delivery"]["unbound"] == 1
        assert unbound_stats["decision_delivery"]["confirmed_decisions"] == 0

        self.notif_cli("bind", "--request", req_c2, "--client", "agterm", "--session", session_c)
        notif_c2 = self.wait_until(
            "REQ_C2 materialized pending notification",
            lambda: (lambda items: items[0] if items else None)(self.notif_cli("list", "--request", req_c2)["notifications"]),
        )
        assert notif_c2["state"] == "pending" and notif_c2["decision_id"] == dec_c2
        sig_dec_c2 = f"artel:decision_requested:{notif_c2['id']}"

        self.start_receive("recv-c2")
        self.wait_until(
            "REQ_C2 decision delivered",
            lambda: self.agterm_entries_for(session_c, signal=sig_dec_c2, exit_code=0),
        )
        queued_c2 = self.wait_until(
            "NOTIF_C2 queued",
            lambda: (
                lambda n: n if n["state"] == "queued" else None
            )(self.notif_cli("show", "--notification", notif_c2["id"])["notification"]),
        )
        self.notif_cli("confirm", "--notification", notif_c2["id"], "--expected-version", str(queued_c2["version"]))
        time.sleep(0.05)
        pre_ans_c2 = [e for e in self.read_invocations() if e["event"] == "prompt" and e["request_id"] == req_c2]
        assert sum(1 for e in pre_ans_c2 if e["role"] == "coordinator") == 1, pre_ans_c2
        assert sum(1 for e in pre_ans_c2 if e["role"] != "coordinator") == 0, pre_ans_c2
        time.sleep(0.02)
        self.req_cli("answer", "--request", req_c2, "--decision", dec_c2, "--choice", "safe")
        self.wait_until(
            "REQ_C2 done",
            lambda: (lambda r: r if r["state"] == "done" else None)(self.req_cli("show", "--request", req_c2)),
        )
        comp_notif_c2 = self.wait_until(
            "REQ_C2 request_completed queued",
            lambda: (
                lambda items: items[0] if len(items) == 1 and items[0]["state"] == "queued" else None
            )(self.notif_cli("list", "--request", req_c2, "--kind", "request_completed")["notifications"]),
        )
        self.wait_until(
            "REQ_C2 request_completed delivered",
            lambda: self.agterm_entries_for(session_c, signal=f"artel:request_completed:{comp_notif_c2['id']}", exit_code=0),
        )
        assert len(self.agterm_entries_for(session_c, signal=sig_dec_c2)) == 1
        inv_c2 = [e for e in self.read_invocations() if e["event"] == "prompt" and e["request_id"] == req_c2]
        assert sum(1 for e in inv_c2 if e["role"] == "coordinator") == 3, inv_c2
        assert sum(1 for e in inv_c2 if e["role"] != "coordinator") == 1, inv_c2

        # C3: Late bind to already-completed request + explicit unbind.
        req_c3 = self.req_cli("create", "--project", self.project, "--goal", "Notify quick complete")["id"]
        self.wait_until(
            "REQ_C3 done",
            lambda: (lambda r: r if r["state"] == "done" else None)(self.req_cli("show", "--request", req_c3)),
        )
        b_c3 = self.notif_cli("bind", "--request", req_c3, "--client", "agterm", "--session", session_c)
        comp_notif_c3 = self.wait_until(
            "REQ_C3 request_completed queued",
            lambda: (
                lambda items: items[0] if len(items) == 1 and items[0]["state"] == "queued" else None
            )(self.notif_cli("list", "--request", req_c3, "--kind", "request_completed")["notifications"]),
        )
        sig_comp_c3 = f"artel:request_completed:{comp_notif_c3['id']}"
        self.wait_until(
            "REQ_C3 request_completed delivered",
            lambda: self.agterm_entries_for(session_c, signal=sig_comp_c3, exit_code=0),
        )
        time.sleep(0.1)
        c3_calls = self.agterm_entries_for(session_c, signal=sig_comp_c3)
        assert len(c3_calls) == 1, c3_calls
        details_c3 = self.notif_cli("details", "--notification", comp_notif_c3["id"])
        assert details_c3["outcome"]["result"]["revision"] and details_c3["delivery_boundary"] == "local_git_revision_only"
        unbound = self.notif_cli("unbind", "--request", req_c3, "--expected-version", str(b_c3["version"]))
        assert unbound["status"] == "revoked" and unbound["version"] == b_c3["version"] + 1
        assert self.notif_cli("binding", "--request", req_c3)["status"] == "revoked"

        proj_stats = self.stats_cli("project", "--project", self.project)
        dd = proj_stats["decision_delivery"]
        assert dd["total_decisions"] == 4, dd
        assert dd["confirmed_decisions"] == 3, dd
        assert dd["unconfirmed_decisions"] == 1, dd
        assert dd["answered_before_confirmation"] == 1, dd
        assert dd["time_to_confirmation"]["known_count"] == 3, dd
        assert dd["confirmation_to_answer"]["known_count"] == 3, dd
        assert proj_stats["waits"]["per_request_totals"]["owner_decision_wait_ms"] >= 0

    def scenario_d_legacy_codex_and_rebind_safety(self):
        legacy_codex_session = str(uuid.uuid4())
        req_legacy = self.req_cli("create", "--project", self.project, "--goal", "Notify quick complete")["id"]
        done_legacy = self.wait_until(
            "REQ_LEGACY done",
            lambda: (lambda r: r if r["state"] == "done" else None)(self.req_cli("show", "--request", req_legacy)),
        )
        rev_legacy = done_legacy["result"]["revision"]
        comp_ev_legacy = self.wait_until(
            "REQ_LEGACY request_completed in watch",
            lambda: next(
                (ev for ev in self.watch_proc.events()
                 if ev["request_id"] == req_legacy and ev["kind"] == "request_completed"),
                None,
            ),
        )
        self.wait_until(
            "watch cursor saved REQ_LEGACY request_completed before legacy SQLite seed",
            lambda: json.loads(self.watch_cursor.read_text(encoding="utf-8"))["last_seq"] >= comp_ev_legacy["seq"],
        )

        # Stop live clients and daemon cleanly before seeding a migrated v16 legacy 'codex' row.
        self.stop_receive()
        self.stop_watch()
        self.stop_daemon(self.daemon_proc)
        self.daemon_proc = None

        legacy_bind_id = str(uuid.uuid4())
        legacy_notif_id = str(uuid.uuid4())
        now_ts = datetime.now(timezone.utc).strftime("%Y-%m-%dT%H:%M:%S.%fZ")
        with sqlite3.connect(self.root / "db/artel.sqlite") as db:
            db.execute(
                """
                INSERT INTO request_notification_bindings(
                    id,request_id,project_id,client,session_id,delivery_mode,status,version,created_at,updated_at,revoked_at
                ) VALUES(?,?,?,'codex',?,'notify_only','active',1,?,?,NULL)
                """,
                (legacy_bind_id, req_legacy, self.project, legacy_codex_session, now_ts, now_ts),
            )
            db.execute(
                """
                INSERT INTO request_notifications(
                    id,request_id,project_id,binding_id,binding_version,client,session_id,delivery_mode,
                    kind,source_id,state,version,attempt_count,revision,event_id,created_at,updated_at
                ) VALUES(?,?,?,?,1,'codex',?,'notify_only','request_completed',?,'pending',1,0,?,?,?,?)
                """,
                (
                    legacy_notif_id, req_legacy, self.project, legacy_bind_id,
                    legacy_codex_session, f"request:{req_legacy}", rev_legacy, comp_ev_legacy["event_id"],
                    now_ts, now_ts,
                ),
            )
            db.commit()

        self.daemon_proc, host, port = self.start_daemon(configured=True)
        self.proxy.set_upstream(host, port)
        self.start_watch()
        self.start_receive("recv-legacy")

        unsupported_ev = self.wait_until(
            "unsupported_client emitted for legacy codex binding",
            lambda: next(
                (
                    ev for ev in self.receive_proc.events()
                    if ev.get("type") == "unsupported_client" and ev.get("notification_id") == legacy_notif_id
                ),
                None,
            ),
        )
        assert unsupported_ev["client"] == "codex" and unsupported_ev.get("recovery") is not None, unsupported_ev
        time.sleep(0.2)
        assert self.agterm_entries_for(legacy_codex_session) == []
        show_legacy = self.notif_cli("show", "--notification", legacy_notif_id)
        assert show_legacy["notification"]["state"] == "pending", show_legacy
        assert show_legacy["notification"]["client"] == "codex", show_legacy
        assert show_legacy["notification"]["attempt_count"] == 0, show_legacy
        assert show_legacy["recovery"]["reason"] == "unsupported_client", show_legacy
        assert self.notif_cli("binding", "--request", req_legacy)["client"] == "codex"

        # Rebind explicitly to an agterm session UUID: supersedes legacy pending record and creates one new agterm notification.
        session_d1 = str(uuid.uuid4())
        rebound_1 = self.notif_cli(
            "bind", "--request", req_legacy, "--client", "agterm", "--session", session_d1, "--expected-version", "1",
        )
        assert rebound_1["client"] == "agterm" and rebound_1["session_id"] == session_d1
        assert rebound_1["version"] == 2 and rebound_1["status"] == "active"
        sup_legacy = self.notif_cli("show", "--notification", legacy_notif_id)["notification"]
        assert sup_legacy["state"] == "superseded" and sup_legacy["superseded_reason"] == "binding_changed", sup_legacy
        assert sup_legacy["attempt_count"] == 0, sup_legacy

        notif_d1 = self.wait_until(
            "rebound agterm request_completed queued",
            lambda: (
                lambda items: items[0] if len(items) == 1 and items[0]["state"] == "queued" else None
            )(self.notif_cli("list", "--request", req_legacy, "--kind", "request_completed", "--active-only")["notifications"]),
        )
        sig_d1 = f"artel:request_completed:{notif_d1['id']}"
        self.wait_until(
            "rebound agterm request_completed delivered to session_d1",
            lambda: self.agterm_entries_for(session_d1, signal=sig_d1, exit_code=0),
        )
        assert len(self.agterm_entries_for(session_d1, signal=sig_d1)) == 1
        assert self.agterm_entries_for(legacy_codex_session) == []

        # Rebinding an already-queued notification to session_d2 must never redirect or duplicate it.
        session_d2 = str(uuid.uuid4())
        rebound_2 = self.notif_cli(
            "bind", "--request", req_legacy, "--client", "agterm", "--session", session_d2, "--expected-version", "2",
        )
        assert rebound_2["client"] == "agterm" and rebound_2["session_id"] == session_d2
        assert rebound_2["version"] == 3 and rebound_2["status"] == "active"
        time.sleep(0.2)
        still_d1 = self.notif_cli("show", "--notification", notif_d1["id"])["notification"]
        assert still_d1["state"] == "queued" and still_d1["session_id"] == session_d1, still_d1
        assert self.agterm_entries_for(session_d2) == []
        assert len(self.notif_cli("list", "--request", req_legacy)["notifications"]) == 2

    def scenario_e_auth_and_isolation(self, req_a, notif_a_id):
        recv_types = {ev.get("type") for ev in self.all_receive_events()}
        expected_types = {"stream_connected", "queued", "retryable_failure", "unknown", "recovery_required", "unsupported_client"}
        assert expected_types <= recv_types, (expected_types - recv_types, recv_types)

        owner_token = self.token.read_text(encoding="utf-8").strip()
        watch_dump = "\n".join(raw for raw, _ in self.all_watch_records()) + "\n" + self.all_watch_stderr()
        receive_dump = "\n".join(raw for raw, _ in self.all_receive_records()) + "\n" + self.all_receive_stderr()
        common_forbidden = (
            owner_token,
            "do-not-leak",
            self.ambient_agterm_session_id,
            str(self.ambient_agterm_socket),
            "Notify happy path",
            "Notify block and recovery",
            "Notify answered before delivery",
            "Notify late bind open",
            "Notify quick complete",
            "Notify multicard summary",
            "Choose output format?",
            "greeting-format",
            "compact",
            "verbose",
            "Pick retry strategy?",
            "retry-policy",
            "bounded",
            "Use local cache?",
            "cache-policy",
            "Select target mode?",
            "target-mode",
            "SECRET-VERIFICATION-PROSE-DO-NOT-LEAK",
            "SECRET-SUMMARY-PROSE-DO-NOT-LEAK",
            "SECRET-MULTICARD-VERIFICATION-PROSE",
            "Итог по двум карточкам",
            "Resume and finish",
            "turn ended without a recorded handoff",
            "partial write",
            "unexpected failure",
            "is busy",
            "aborted",
        )
        extra_strict_forbidden = ("manual", "fast", "safe")
        for secret in common_forbidden:
            assert secret not in watch_dump, (secret, "watch_dump")
            assert secret not in receive_dump, (secret, "receive_dump")
        for secret in extra_strict_forbidden:
            assert secret not in watch_dump, (secret, "watch_dump")
        for entry in self.read_agterm_log():
            argv_and_signal = json.dumps({"argv": entry["argv"], "signal": entry["signal"], "env": entry["env"]})
            for secret in common_forbidden + extra_strict_forbidden:
                assert secret not in argv_and_signal, (secret, entry)
        events_page = self.req_cli("events", "--project", self.project, "--after", "0", "--limit", "100")
        all_watch = self.all_watch_events()
        assert events_page["events"] and len(events_page["events"]) == len(all_watch), (len(events_page["events"]), len(all_watch))
        assert [ev["event_id"] for ev in events_page["events"]] == [ev["event_id"] for ev in all_watch]

        grant_path = self.root / "private/coord.grant"
        subprocess.check_output(
            [
                BIN / "artelctl", "requests", "credential",
                "--endpoint", self.proxy.endpoint, "--token-file", self.token,
                "--request", req_a, "--participant", "coordinator", "--output", grant_path,
            ],
            env=self.env, text=True, timeout=5,
        )
        grant = json.loads(grant_path.read_text(encoding="utf-8"))
        for path in (
            "/acp/v1/events",
            "/acp/v1/stream",
            "/acp/v1/notifications",
            f"/acp/v1/notifications/{notif_a_id}",
            f"/acp/v1/requests/{req_a}/notification-binding",
        ):
            status = self.http_status("GET", path, grant["token"], participant="coordinator")
            assert status == 401, (path, status)

        scoped_token = self.root / "private/coord.token"
        scoped_token.write_text(grant["token"] + "\n", encoding="utf-8")
        scoped_token.chmod(0o600)
        for cmd_args in (
            ["notifications", "list", "--endpoint", self.proxy.endpoint, "--token-file", str(scoped_token)],
            ["notifications", "details", "--notification", notif_a_id, "--endpoint", self.proxy.endpoint, "--token-file", str(scoped_token)],
            ["requests", "events", "--endpoint", self.proxy.endpoint, "--token-file", str(scoped_token)],
        ):
            res = subprocess.run([BIN / "artelctl", *cmd_args], env=self.env, capture_output=True, text=True, timeout=5)
            assert res.returncode == 1, (cmd_args, res.returncode, res.stderr)

        snap = self.snapshot_cli()
        assert snap["tasks"] == [], snap
        assert snap["queues"] == [{"project_id": self.project, "queue_version": 1, "task_ids": []}], snap
        assert snap["event_seq"] == 1, snap
        assert self.git("rev-parse", "HEAD").strip() == self.base_head
        assert self.git("symbolic-ref", "--short", "HEAD").strip() == self.base_branch
        assert self.git("status", "--porcelain") == ""

    def scenario_f_multicard_summary_completion(self):
        session_mc = str(uuid.uuid4())
        req_mc = self.req_cli("create", "--project", self.project, "--goal", "Notify multicard summary")["id"]
        self.notif_cli("bind", "--request", req_mc, "--client", "agterm", "--session", session_mc)

        done_mc = self.wait_until(
            "REQ_MC multicard done",
            lambda: (lambda r: r if r["state"] == "done" else None)(self.req_cli("show", "--request", req_mc)),
            timeout=30,
        )
        assert len(done_mc["result"]["cards"]) == 2, done_mc
        comp_notif_mc = self.wait_until(
            "REQ_MC request_completed queued",
            lambda: (
                lambda items: items[0] if len(items) == 1 and items[0]["state"] == "queued" else None
            )(self.notif_cli("list", "--request", req_mc, "--kind", "request_completed")["notifications"]),
        )
        sig_mc = f"artel:request_completed:{comp_notif_mc['id']}"
        self.wait_until(
            "REQ_MC request_completed delivered",
            lambda: self.agterm_entries_for(session_mc, signal=sig_mc, exit_code=0),
        )
        assert len(self.agterm_entries_for(session_mc, signal=sig_mc)) == 1
        assert SIGNAL_PATTERN.match(sig_mc), sig_mc
        # The notification receiver and watch consume independent SSE streams.
        self.wait_until(
            "REQ_MC request_completed visible in watch",
            lambda: any(ev["event_id"] == comp_notif_mc["event_id"] for ev in self.watch_proc.events()),
        )
        return req_mc, comp_notif_mc["id"], done_mc

    def scenario_h_watch_until_attention(self):
        # Stop long-lived watch/receive cleanly first (verifying normal watch exits 0 on SIGTERM).
        self.stop_receive(check_rc=True)
        self.stop_watch(check_rc=True)
        self.wait_until("all prior SSE streams closed", lambda: self.proxy.stream_count() == 0)

        att_cursor = self.root / "private/watch-attention.cursor.json"
        req_att = self.req_cli("create", "--project", self.project, "--goal", "Notify block and recovery")["id"]
        base_cmd = [
            BIN / "artelctl", "requests", "watch",
            "--endpoint", self.proxy.endpoint,
            "--token-file", self.token,
            "--request", req_att,
            "--cursor-file", att_cursor,
            "--until", "attention",
        ]

        # Run 1: waits for decision_requested, writes 1 JSON line, persists cursor, exits 0.
        res1 = subprocess.run(base_cmd, env=self.env, capture_output=True, text=True, timeout=20)
        assert res1.returncode == 0, (res1.returncode, res1.stdout, res1.stderr)
        lines1 = [line for line in res1.stdout.splitlines() if line.strip()]
        assert len(lines1) == 1, lines1
        raw_ev1 = lines1[0]
        for secret in ("Pick retry strategy?", "bounded", "manual", "retry-policy"):
            assert secret not in raw_ev1, (secret, raw_ev1)
        ev1 = json.loads(raw_ev1)
        assert ev1["kind"] == "decision_requested" and ev1["request_id"] == req_att, ev1
        saved1 = json.loads(att_cursor.read_text(encoding="utf-8"))
        assert saved1["last_seq"] == ev1["seq"] and saved1["last_event_id"] == ev1["event_id"], saved1

        # Run 2: reconnects across proxy drop with duplicate ev1 replay, skips decision_answered, returns work_blocked.
        self.wait_until("attention watch run 1 closed", lambda: self.proxy.stream_count() == 0)
        proc2 = subprocess.Popen(base_cmd, env=self.env, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
        try:
            self.wait_until("attention watch run 2 connected", lambda: self.proxy.stream_count() == 1)
            dup_frame = f"id: {ev1['seq']}\nevent: {ev1['kind']}\ndata: {raw_ev1}\n\n".encode("utf-8")
            self.proxy.arm_duplicate_sse_frame(dup_frame, count=1)
            self.proxy.drop_streams()
            self.wait_until("attention watch run 2 reconnected", lambda: self.proxy.stream_count() == 1)
            self.wait_until("duplicate sent on reconnected stream", self.proxy.duplicate_sent.is_set)
            assert proc2.poll() is None, "duplicate replayed decision_requested must not satisfy run 2"

            # Initiator reads current state via authenticated CLI before answering.
            decisions = self.req_cli("decisions", "--request", req_att)["items"]
            assert len(decisions) == 1 and decisions[0]["id"] == ev1["decision_id"], decisions
            self.req_cli("answer", "--request", req_att, "--decision", ev1["decision_id"], "--choice", "bounded")

            out2, err2 = proc2.communicate(timeout=20)
            assert proc2.returncode == 0, (proc2.returncode, out2, err2)
        finally:
            if proc2.poll() is None:
                proc2.kill()
                proc2.wait(timeout=5)
        lines2 = [line for line in out2.splitlines() if line.strip()]
        assert len(lines2) == 1, lines2
        ev2 = json.loads(lines2[0])
        assert ev2["kind"] == "work_blocked" and ev2["request_id"] == req_att and ev2["block_source"] == "acp", ev2
        saved2 = json.loads(att_cursor.read_text(encoding="utf-8"))
        assert saved2["last_seq"] == ev2["seq"] and saved2["last_event_id"] == ev2["event_id"], saved2

        # Run 3: reads channel, unblocks coordinator, skips card_done, returns request_completed.
        chan = self.req_cli("channel", "--request", req_att)["items"]
        assert chan, chan
        self.req_cli("message", "--request", req_att, "--recipient", "coordinator", "--text", "Resume and finish")
        self.wait_until("attention watch run 2 closed", lambda: self.proxy.stream_count() == 0)
        res3 = subprocess.run(base_cmd, env=self.env, capture_output=True, text=True, timeout=20)
        assert res3.returncode == 0, (res3.returncode, res3.stdout, res3.stderr)
        lines3 = [line for line in res3.stdout.splitlines() if line.strip()]
        assert len(lines3) == 1, lines3
        ev3 = json.loads(lines3[0])
        assert ev3["kind"] == "request_completed" and ev3["request_id"] == req_att and ev3["revision"], ev3
        saved3 = json.loads(att_cursor.read_text(encoding="utf-8"))
        assert saved3["last_seq"] == ev3["seq"] and saved3["last_event_id"] == ev3["event_id"], saved3

        self.wait_until("attention watch run 3 closed", lambda: self.proxy.stream_count() == 0)
        # SIGINT and SIGTERM while connected before any new event must exit non-zero with empty stdout.
        for sig in (signal.SIGINT, signal.SIGTERM):
            proc = subprocess.Popen(base_cmd, env=self.env, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
            try:
                self.wait_until(f"attention watch connected before {sig.name}", lambda: self.proxy.stream_count() == 1)
                proc.send_signal(sig)
                out_s, err_s = proc.communicate(timeout=10)
                assert proc.returncode == 1 and out_s == "", (sig.name, proc.returncode, out_s, err_s)
            finally:
                if proc.poll() is None:
                    proc.kill()
                    proc.wait(timeout=5)
            self.wait_until(f"stream closed after {sig.name}", lambda: self.proxy.stream_count() == 0)

        # SIGINT and SIGTERM during reconnect (daemon down) must also exit non-zero with empty stdout.
        self.stop_daemon(self.daemon_proc)
        self.daemon_proc = None
        for sig in (signal.SIGINT, signal.SIGTERM):
            before = self.proxy.accept_count()
            proc = subprocess.Popen(base_cmd, env=self.env, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
            try:
                self.wait_until(
                    f"attention watch reconnecting before {sig.name}",
                    lambda b=before: self.proxy.accept_count() >= b + 2,
                )
                assert proc.poll() is None, "watch --until attention should still be reconnecting while daemon is down"
                proc.send_signal(sig)
                out_s, err_s = proc.communicate(timeout=10)
                assert proc.returncode == 1 and out_s == "", (sig.name, proc.returncode, out_s, err_s)
            finally:
                if proc.poll() is None:
                    proc.kill()
                    proc.wait(timeout=5)

    def scenario_g_summary_restart_reread_no_models(self, req_mc, mc_notif_id, done_mc, decision_notif_id):
        # Stop receiver/watch and restart daemon WITHOUT ACP config (zero models available).
        self.stop_receive(check_rc=True)
        self.stop_watch(check_rc=True)
        inv_before = len(self.read_invocations())
        self.stop_daemon(self.daemon_proc)
        self.daemon_proc, host, port = self.start_daemon(configured=False)
        self.proxy.set_upstream(host, port)

        ws = done_mc["workspace"]
        rev = done_mc["result"]["revision"]
        expected_summary = (
            "Итог по двум карточкам:\n"
            "- Выполнены core и cli.\n"
            "- Проверено локально.\n"
            "Ограничения: только локальная ветка."
        )

        # Default JSON remains structured for agents and preserves summary, verification, cards, and workspace.
        outcome_json = self.req_cli("result", "--request", req_mc)
        assert outcome_json["result"]["summary"] == expected_summary, outcome_json
        assert outcome_json["result"]["verification"] == "SECRET-MULTICARD-VERIFICATION-PROSE", outcome_json
        assert len(outcome_json["result"]["cards"]) == 2, outcome_json
        assert outcome_json["result"]["revision"] == rev and outcome_json["workspace"] == ws, outcome_json

        details_json = self.notif_cli("details", "--notification", mc_notif_id)
        assert details_json["delivery_boundary"] == "local_git_revision_only", details_json
        assert details_json["outcome"] == outcome_json, details_json

        # Text mode in requests result and notifications details match identically and repeat cleanly after restart.
        result_text_1 = self.req_cli_text("result", "--request", req_mc, "--format", "text")
        details_text_1 = self.notif_cli_text("details", "--notification", mc_notif_id, "--format", "text")
        assert result_text_1 == details_text_1, (result_text_1, details_text_1)

        for expected_part in (
            expected_summary,
            f"Проверенная ревизия: {rev}",
            f"Ветка: {ws['branch']}",
            f"Рабочая копия: {ws['path']}",
            "Поставка: локальная ревизия Git, изменения не опубликованы.",
        ):
            assert expected_part in result_text_1, (expected_part, result_text_1)
        assert "SECRET-MULTICARD-VERIFICATION-PROSE" not in result_text_1, result_text_1
        for card in outcome_json["result"]["cards"]:
            assert card["card_id"] not in result_text_1, (card["card_id"], result_text_1)

        # Repeated reads produce identical output with zero model invocations.
        result_text_2 = self.req_cli_text("result", "--request", req_mc, "--format", "text")
        details_text_2 = self.notif_cli_text("details", "--notification", mc_notif_id, "--format", "text")
        assert result_text_2 == result_text_1 and details_text_2 == details_text_1
        assert len(self.read_invocations()) == inv_before, "re-reading summary must not invoke any adapter"

        # Non-completion notifications reject --format text with a clear JSON hint while preserving default JSON.
        dec_text = subprocess.run(
            [
                BIN / "artelctl", "notifications", "details",
                "--endpoint", self.proxy.endpoint, "--token-file", self.token,
                "--notification", decision_notif_id, "--format", "text",
            ],
            env=self.env, capture_output=True, text=True, encoding="utf-8", timeout=5,
        )
        assert dec_text.returncode == 1, (dec_text.returncode, dec_text.stdout, dec_text.stderr)
        assert "request_completed" in dec_text.stderr and "--format json" in dec_text.stderr, dec_text.stderr

        # Scoped token stays rejected in text mode too.
        scoped_token = self.root / "private/coord.token"
        scoped_text = subprocess.run(
            [
                BIN / "artelctl", "notifications", "details",
                "--endpoint", self.proxy.endpoint, "--token-file", str(scoped_token),
                "--notification", mc_notif_id, "--format", "text",
            ],
            env=self.env, capture_output=True, text=True, encoding="utf-8", timeout=5,
        )
        assert scoped_text.returncode == 1, (scoped_text.returncode, scoped_text.stderr)

    def run(self):
        self.bootstrap()
        self.daemon_proc, host, port = self.start_daemon(configured=True)
        self.proxy = LoopbackProxy(host, port)
        try:
            req_a, notif_a_id = self.scenario_a_happy_path_and_sse_dedup()
            self.scenario_b_backoff_restart_unknown_block_and_recovery()
            self.scenario_c_answered_before_delivery_and_late_bindings()
            self.scenario_d_legacy_codex_and_rebind_safety()
            req_mc, mc_notif_id, done_mc = self.scenario_f_multicard_summary_completion()
            self.scenario_e_auth_and_isolation(req_a, notif_a_id)
            self.scenario_h_watch_until_attention()
            self.scenario_g_summary_restart_reread_no_models(req_mc, mc_notif_id, done_mc, notif_a_id)
        finally:
            self.stop_receive(check_rc=False)
            self.stop_watch(check_rc=False)
            if self.proxy is not None:
                self.proxy.close()
            self.stop_daemon(self.daemon_proc)
            self.daemon_proc = None


if __name__ == "__main__":
    with tempfile.TemporaryDirectory(prefix="artel-notify-e2e-") as directory:
        os.umask(0o077)
        NotificationsAcceptance(Path(directory).resolve()).run()
    print("Notifications E2E acceptance passed (SSE stream, agterm notify_only, opaque signal/env zero-leakage, legacy codex rejection, reconnect dedup, SIGKILL recovery, late bind, details, metrics, auth)")
