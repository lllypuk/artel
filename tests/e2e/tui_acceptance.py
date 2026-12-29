"""Isolated PTY end-to-end acceptance for arteltui (Epic 9, steps 1 and 2a).

Observed failures protected by this acceptance check (not observable via CLI tests):
- Owner misses an open question or blocker in one project while another project is actively
  developing, or cannot see empty active projects alongside active/queued/collapsed-done work.
- Owner loses their selected request in the feed when an external CLI answer removes an
  attention item above it, or when opening/closing the "Время и ревью" report.
- Rendered "Время и ревью" metrics diverge from artelctl stats request / stats reviews on
  multi-round revmux requests, requests without reviews, or active ongoing requests.
- "Время и ревью" shows only the summed decision wait, so the owner cannot see when a
  question was asked, which one is still open, or how long it has been waiting; or the
  question timeline renders question/option text instead of identifiers and times.
- Control/escape sequences in untrusted request/question text leak raw ANSI/OSC to the PTY,
  or owner credentials leak into terminal output.
- Exiting arteltui fails to restore raw TTY termios / alternate screen or interferes with
  the running daemon queue.
"""
from contextlib import contextmanager
import fcntl
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import os
from pathlib import Path
import pty
import re
import secrets
import select
import signal
import struct
import subprocess
import sys
import tempfile
import termios
import threading
import time
from urllib.parse import urlparse
import uuid

from verified_tls import VerifiedHTTPSConnection, fixture_tls

ROOT = Path(__file__).resolve().parents[2]
BIN = Path(os.environ["ARTEL_TEST_BIN_DIR"])
PYTHON_BIN = os.path.realpath(sys.executable)

ANSI_CSI_RE = re.compile(r"\x1b\[[0-9;?]*[ -/]*[@-~]")
ANSI_OSC_RE = re.compile(r"\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)")

FIXTURE_AGENT_CODE = r'''
import json
import os
from pathlib import Path
import subprocess
import sys
import time

mode = sys.argv[1]
hold_file = Path(sys.argv[2])
role = os.environ["ARTEL_ACP_PARTICIPANT"]

if mode == "block-setup":
    sys.exit(78)

model = "gpt-6.2-astra" if role == "coordinator" else "gemini-pro-orchestrator-neon"
model_value = "other"
level_value = "low"
session_id = ""

def send(data):
    print(json.dumps({"jsonrpc": "2.0", **data}), flush=True)

def options():
    res = [{"id": "model", "type": "select", "currentValue": model_value,
            "options": [{"group": "models", "name": "Models",
                         "options": [{"value": model, "name": model}, {"value": "other", "name": "Other"}]}]}]
    if role == "coordinator":
        res.append({"id": "reasoning_effort", "type": "select", "currentValue": level_value,
                    "options": [{"value": "low"}, {"value": "high"}]})
    return res

def cli(command, *args):
    return json.loads(subprocess.check_output(
        [os.environ["ARTEL_ACP_CLI"], "requests", command, "--endpoint",
         os.environ["ARTEL_ACP_ENDPOINT"], *args], text=True, timeout=15))

def run_turn():
    req = cli("show")
    cards = cli("cards")["items"]
    decisions = cli("decisions")["items"]
    goal = req["goal"]

    if mode == "done-fast":
        if role == "coordinator":
            if req["state"] == "todo":
                cli("start")
                cli("add-card", "--title", "Базовый модуль")
                return
            for card in cards:
                if card["state"] == "review":
                    cli("move", "--card", card["id"], "--state", "review", "--review-action", "accept",
                        "--expected-version", str(card["version"]), "--reason", "Проверено")
                    cli("close", "--revision", card["revision"], "--verification", "make test",
                        "--summary", "Готов базовый модуль")
                    return
        else:
            card = cli("card", "--card", role)
            if card["state"] == "planned":
                moved = cli("move", "--card", role, "--state", "development",
                            "--expected-version", str(card["version"]))
                Path("done.txt").write_text("ok\n", encoding="utf-8")
                subprocess.check_call(["git", "add", "done.txt"])
                subprocess.check_call(["git", "-c", "user.name=Dev", "-c", "user.email=dev@example.invalid",
                                       "commit", "-qm", "done"])
                sha = subprocess.check_output(["git", "rev-parse", "HEAD"], text=True).strip()
                cli("move", "--card", role, "--state", "review",
                    "--expected-version", str(moved["version"]), "--revision", sha)
        return

    if mode == "revmux-2rounds":
        if role == "coordinator":
            reviews = cli("reviews")["items"]
            if req["state"] == "todo":
                cli("start")
                cli("add-card", "--title", "Модуль отчёта")
                return
            card = cards[0]
            if card["state"] == "review" and card.get("review_status") == "pending_review":
                done_card = cli("move", "--card", card["id"], "--state", "review", "--review-action", "accept",
                                "--expected-version", str(card["version"]), "--reason", "Принято на проверку")
                cli("request-review", "--revision", done_card["revision"], "--verification", "make test",
                    "--card-version", f'{done_card["id"]}@{done_card["version"]}')
                return
            if card["state"] == "review" and card.get("review_status") == "accepted" and reviews:
                latest = reviews[-1]
                if latest["state"] == "failed":
                    cli("move", "--card", card["id"], "--state", "review", "--review-action", "rework",
                        "--expected-version", str(card["version"]), "--reason", "Доработать по ревью")
                    return
                if latest["state"] == "passed":
                    cli("close", "--revision", latest["head_revision"], "--verification", "make check",
                        "--summary", "Готов модуль с ревью",
                        "--card-version", f'{card["id"]}@{card["version"]}')
                    return
            return
        card = cli("card", "--card", role)
        if card["state"] == "planned":
            moved = cli("move", "--card", role, "--state", "development",
                        "--expected-version", str(card["version"]))
            Path("report.txt").write_text("v1\n", encoding="utf-8")
            subprocess.check_call(["git", "add", "report.txt"])
            subprocess.check_call(["git", "-c", "user.name=Dev", "-c", "user.email=dev@example.invalid",
                                   "commit", "-qm", "v1"])
            sha = subprocess.check_output(["git", "rev-parse", "HEAD"], text=True).strip()
            cli("move", "--card", role, "--state", "review",
                "--expected-version", str(moved["version"]), "--revision", sha)
        elif card["state"] == "review" and card.get("review_status") == "rework_requested":
            Path("report.txt").write_text("v2-fixed\n", encoding="utf-8")
            subprocess.check_call(["git", "add", "report.txt"])
            subprocess.check_call(["git", "-c", "user.name=Dev", "-c", "user.email=dev@example.invalid",
                                   "commit", "-qm", "v2"])
            sha = subprocess.check_output(["git", "rev-parse", "HEAD"], text=True).strip()
            cli("move", "--card", role, "--state", "review", "--review-action", "resubmit",
                "--expected-version", str(card["version"]), "--revision", sha)
        return

    if mode == "alpha-active":
        if role == "coordinator":
            if req["state"] == "todo":
                cli("start")
                cli("add-card", "--title", "Разработка движка")
            return
        card = cli("card", "--card", role)
        if card["state"] == "planned":
            cli("move", "--card", role, "--state", "development",
                "--expected-version", str(card["version"]))
        deadline = time.monotonic() + 30
        while hold_file.exists() and time.monotonic() < deadline:
            time.sleep(0.05)
        return

    if mode == "beta-ask":
        if role == "coordinator":
            if req["state"] == "todo":
                cli("start")
                cli("add-card", "--title", "Отчётность проекта")
                cli("ask",
                    "--question", "Какой формат отчёта использовать? \x1b]0;INJECTED_OSC\x07",
                    "--scope", "Формат вывода",
                    "--option", "Компактный JSON",
                    "--option", "Подробный Markdown",
                    "--recommendation", "Компактный JSON")
                return
            if decisions and decisions[0].get("choice"):
                cli("message", "--recipient", cards[0]["id"], "--text", "Принято: " + decisions[0]["choice"])
                return
        else:
            deadline = time.monotonic() + 30
            while hold_file.exists() and time.monotonic() < deadline:
                time.sleep(0.05)
        return

for line in sys.stdin:
    msg = json.loads(line)
    mid = msg.get("id")
    method = msg["method"]
    params = msg.get("params") or {}
    if method == "initialize":
        send({"id": mid, "result": {"protocolVersion": 1, "agentCapabilities": {"loadSession": True},
                                    "agentInfo": {"name": "fixture", "version": "1.0"}}})
    elif method in ("session/new", "session/load"):
        session_id = params.get("sessionId") or f"sess-{os.getpid()}"
        send({"id": mid, "result": {"sessionId": session_id, "configOptions": options()}})
    elif method == "session/set_config_option":
        if params["configId"] == "model":
            model_value = params["value"]
        else:
            level_value = params["value"]
        send({"id": mid, "result": {"configOptions": options()}})
    elif method == "session/prompt":
        run_turn()
        usage = {"inputTokens": 420, "outputTokens": 180, "totalTokens": 600}
        send({"id": mid, "result": {"stopReason": "end_turn", "usage": usage}})
        break
'''


def set_pty_winsize(fd, rows, cols):
    packed = struct.pack("HHHH", rows, cols, 0, 0)
    fcntl.ioctl(fd, termios.TIOCSWINSZ, packed)


def strip_ansi(text):
    text = ANSI_OSC_RE.sub("", text)
    text = ANSI_CSI_RE.sub("", text)
    return text


class PtyScreen:
    """Captures raw PTY bytes and parses the latest rendered frame after ESC[H."""

    def __init__(self, master_fd):
        self.master_fd = master_fd
        self.raw = bytearray()

    def pump(self, timeout=0.05):
        end = time.monotonic() + timeout
        while True:
            rem = max(0.0, end - time.monotonic())
            r, _, _ = select.select([self.master_fd], [], [], rem)
            if not r:
                break
            try:
                chunk = os.read(self.master_fd, 8192)
            except OSError:
                break
            if not chunk:
                break
            self.raw.extend(chunk)
            end = time.monotonic() + 0.02

    def latest_frame_plain(self):
        text = self.raw.decode("utf-8", errors="replace")
        marker = "\x1b[H"
        idx = text.rfind(marker)
        frame = text[idx + len(marker):] if idx >= 0 else text
        return strip_ansi(frame)

    def wait_for(self, label, predicate, timeout=12.0):
        deadline = time.monotonic() + timeout
        while time.monotonic() < deadline:
            self.pump(timeout=0.05)
            frame = self.latest_frame_plain()
            if predicate(frame):
                return frame
        raise AssertionError(f"timed out waiting for {label}; latest frame:\n{self.latest_frame_plain()}")

    def send(self, data):
        os.write(self.master_fd, data.encode("utf-8") if isinstance(data, str) else data)


class TuiAcceptance:
    def __init__(self, root):
        self.root = root
        self.token = root / "private/owner.token"
        self.config = root / "private/acp.json"
        self.hold_file = root / "dev_hold.flag"
        self.hold_file.write_text("hold\n", encoding="utf-8")
        self.agent_script = root / "fixture_agent.py"
        self.agent_script.write_text(FIXTURE_AGENT_CODE, encoding="utf-8")
        self.agent_script.chmod(0o700)

        for name in ("private", "owner-home", "tmp", "coord-home", "dev-home", "bin", "revmux-config", "revmux-home"):
            (root / name).mkdir(mode=0o700)
        self.revmux_bin = self._write_fake_revmux()

        self.env = {
            "PATH": "/usr/bin:/bin",
            "HOME": str(root / "owner-home"),
            "TMPDIR": str(root / "tmp"),
            "GIT_CONFIG_NOSYSTEM": "1",
            "TERM": "xterm-256color",
            "LANG": "C.UTF-8",
            "LC_ALL": "C.UTF-8",
        }
        self.repos = {}
        for slug in ("alpha", "beta", "gamma", "delta"):
            repo = root / f"repo-{slug}"
            repo.mkdir(mode=0o700)
            self._init_repo(repo)
            self.repos[slug] = repo
        self.projects = {}
        self.endpoint = ""

    def _write_fake_revmux(self):
        for tool_name in ("agy", "codex"):
            stub = self.root / "bin" / tool_name
            stub.write_text("#!/bin/sh\nexit 0\n", encoding="utf-8")
            stub.chmod(0o700)
        script_path = self.root / "bin/fake-revmux"
        script = f"""#!{PYTHON_BIN}
import json, os, sys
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
    print(json.dumps({{"profiles": [
        {{"name": "hybrid", "roster": [{{"executor": "agy"}}], "stages": [{{"executor": "codex"}}]}},
        {{"name": "hybrid-final", "roster": [{{"executor": "agy"}}], "stages": [{{"executor": "codex"}}]}},
    ]}}))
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
        "task_dir": task_dir, "task_file": task_file, "round_dir": round_dir,
        "input_dir": input_dir, "scope": os.path.join(input_dir, "scope.md"),
        "goal": os.path.join(input_dir, "goal.md"), "created": created,
    }}))
    sys.exit(0)

round_dir = Path(tasks_dir) / task / run_name
scope_path = str(round_dir / "input" / "scope.md")
if run_name == "01-initial":
    print(json.dumps({{
        "scope": {{"task": task, "run": run_name, "scope_path": scope_path}},
        "sources": {{
            "expected": 2, "reported": 2, "degraded": [],
            "agents": [
                {{"name": "reviewer", "degraded": False, "tokens": 9000}},
                {{"name": "adversarial", "degraded": False, "tokens": 3000}},
            ],
        }},
        "findings": [{{"id": "maj-1", "file": "report.txt", "line": 1, "severity": "major", "confidence": 95,
                       "title": "Fix v1", "body": "Update v1", "fix": "Set v2-fixed", "verdict": "confirmed",
                       "sources": ["reviewer"], "lenses": ["bugs"]}}],
        "open_questions": [],
        "gate_passed": False,
        "gating_count": 1,
        "stats": {{
            "started_at": "2026-12-15T12:00:00Z",
            "finished_at": "2026-12-15T12:00:04.1Z",
            "duration_ms": 4100,
            "tokens": 12000,
        }},
    }}))
    sys.exit(1)

print(json.dumps({{
    "scope": {{"task": task, "run": run_name, "scope_path": scope_path}},
    "sources": {{
        "expected": 2, "reported": 2, "degraded": [],
        "agents": [
            {{"name": "reviewer", "degraded": False, "tokens": 4500}},
            {{"name": "adversarial", "degraded": False, "tokens": 2000}},
        ],
    }},
    "findings": [],
    "open_questions": [],
    "gate_passed": True,
    "gating_count": 0,
    "stats": {{
        "started_at": "2026-12-15T12:05:00Z",
        "finished_at": "2026-12-15T12:05:02.3Z",
        "duration_ms": 2300,
        "tokens": 6500,
    }},
}}))
sys.exit(0)
"""
        script_path.write_text(script, encoding="utf-8")
        script_path.chmod(0o700)
        return script_path

    def _init_repo(self, repo):
        subprocess.check_call(["git", "init", "-q"], cwd=repo, env=self.env, timeout=5)
        (repo / "README.md").write_text("base\n", encoding="utf-8")
        subprocess.check_call(["git", "add", "README.md"], cwd=repo, env=self.env, timeout=5)
        subprocess.check_call(
            ["git", "-c", "user.name=Owner", "-c", "user.email=owner@example.invalid", "commit", "-qm", "base"],
            cwd=repo, env=self.env, timeout=5,
        )

    @contextmanager
    def daemon(self, configured=True, listen="127.0.0.1:0"):
        args = [
            str(BIN / "arteld"),
            "--listen", listen,
            "--data-dir", str(self.root / "db"),
            "--token-file", str(self.token),
        ]
        if configured:
            args.extend(["--acp-config", str(self.config)])
        with subprocess.Popen(args, cwd=self.root, env=self.env, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True) as proc:
            try:
                assert select.select([proc.stdout], [], [], 10)[0], "daemon startup timed out"
                line = proc.stdout.readline().strip()
                match = re.fullmatch(r"arteld: listening (127\.0\.0\.1:[0-9]+)", line)
                assert match, f"unexpected daemon banner: {line}"
                self.endpoint = "https://" + match[1]
                yield proc
            finally:
                if proc.poll() is None:
                    proc.terminate()
                    try:
                        proc.wait(timeout=10)
                    except subprocess.TimeoutExpired:
                        proc.kill()
                        proc.wait(timeout=5)
                assert proc.returncode == 0, f"daemon exited {proc.returncode}: {proc.stderr.read()}"

    def cli(self, *args):
        out = subprocess.check_output(
            [str(BIN / "artelctl"), *args, "--endpoint", self.endpoint, "--token-file", str(self.token)],
            env=self.env, text=True, timeout=10,
        )
        return json.loads(out)

    def wait_until(self, label, predicate, timeout=20.0):
        deadline = time.monotonic() + timeout
        while time.monotonic() < deadline:
            val = predicate()
            if val:
                return val
            time.sleep(0.05)
        raise AssertionError(f"timed out waiting for {label}")

    def bootstrap_projects(self):
        with self.daemon(configured=False):
            names = {
                "alpha": "Альфа",
                "beta": "Бета",
                "gamma": "Гамма",
                "delta": "Дельта",
            }
            for slug, name in names.items():
                args = ["projects", "register", "--name", name, "--root", str(self.repos[slug])]
                if slug == "beta":
                    args.extend(["--review-mode", "revmux"])
                rec = self.cli(*args)
                self.projects[slug] = rec["id"]

        def profile_pair(mode, with_review=False):
            cmd = [PYTHON_BIN, "-B", str(self.agent_script), mode, str(self.hold_file)]
            prof = {
                "coordinator": {
                    "command": cmd,
                    "home": str(self.root / "coord-home"),
                    "model": "gpt-6.2-astra",
                    "level": {"id": "reasoning_effort", "value": "high"},
                },
                "developer": {
                    "command": cmd,
                    "home": str(self.root / "dev-home"),
                    "model": "gemini-pro-orchestrator-neon",
                },
            }
            if with_review:
                prof["review"] = {
                    "binary": str(self.revmux_bin),
                    "config_dir": str(self.root / "revmux-config"),
                    "home": str(self.root / "revmux-home"),
                    "path_dirs": [str(self.root / "bin"), str(Path(PYTHON_BIN).parent)],
                    "timeout_seconds": 30,
                    "initial_profile": "hybrid",
                    "confirm_profile": "hybrid-final",
                    "max_rounds": 3,
                }
            return prof

        # Step 1: fast-complete one request without revmux (Alpha) and one with 2-round revmux + return (Beta).
        self._write_config({
            "alpha": profile_pair("done-fast"),
            "beta": profile_pair("revmux-2rounds", with_review=True),
        })
        with self.daemon(configured=True):
            done_req = self.cli("requests", "create", "--project", self.projects["alpha"],
                                "--goal", "Подготовить базовый модуль")["id"]
            self.wait_until("alpha done request", lambda: self.cli("requests", "show", "--request", done_req)["state"] == "done")
            self.done_req = done_req

            done_rev_req = self.cli("requests", "create", "--project", self.projects["beta"],
                                    "--goal", "Проверить отчёт с ревью")["id"]
            self.wait_until("beta 2-round revmux done request", lambda: self.cli("requests", "show", "--request", done_rev_req)["state"] == "done", timeout=30.0)
            self.done_rev_req = done_rev_req

        # Step 2: configure live multi-project scenario.
        self._write_config({
            "alpha": profile_pair("alpha-active"),
            "beta": profile_pair("beta-ask", with_review=True),
            "delta": profile_pair("block-setup"),
        })

    def _write_config(self, by_slug):
        cfg = {
            "artelctl": str(BIN / "artelctl"),
            "turn_timeout_seconds": 60,
            "projects": {self.projects[slug]: prof for slug, prof in by_slug.items()},
        }
        self.config.write_text(json.dumps(cfg), encoding="utf-8")
        self.config.chmod(0o600)

    def run_scenario(self):
        self.bootstrap_projects()
        secret_token = self.token.read_text(encoding="utf-8").strip()

        with self.daemon(configured=True) as daemon_proc:
            self.alpha_dev = self.cli("requests", "create", "--project", self.projects["alpha"],
                                      "--goal", "Реализовать движок обработки")["id"]
            self.wait_until(
                "alpha developer running",
                lambda: any(
                    item["role"] == "developer"
                    for item in self.cli("stats", "project", "--project", self.projects["alpha"])["live"]["running"]
                ),
            )

            self.alpha_queue = self.cli("requests", "create", "--project", self.projects["alpha"],
                                        "--goal", "Вторая задача в очереди Альфы")["id"]
            self.beta_ask = self.cli("requests", "create", "--project", self.projects["beta"],
                                     "--goal", "Выбрать формат отчёта Беты")["id"]
            self.delta_block = self.cli("requests", "create", "--project", self.projects["delta"],
                                        "--goal", "Проверить сбой адаптера Дельты")["id"]

            self.wait_until("beta waiting for owner", lambda: len(
                self.cli("stats", "project", "--project", self.projects["beta"])["live"]["waiting_for_owner"]
            ) == 1)
            self.wait_until("delta blocked", lambda: len(
                self.cli("stats", "project", "--project", self.projects["delta"])["live"]["blocked"]
            ) == 1)

            beta_dec_id = self.cli("requests", "decisions", "--request", self.beta_ask)["items"][0]["id"]

            master_fd, slave_fd = pty.openpty()
            try:
                set_pty_winsize(slave_fd, 32, 120)
                orig_termios = termios.tcgetattr(slave_fd)

                proc = subprocess.Popen(
                    [str(BIN / "arteltui"), "--endpoint", self.endpoint, "--token-file", str(self.token), "--refresh", "200ms"],
                    stdin=slave_fd, stdout=slave_fd, stderr=slave_fd,
                    env=self.env, close_fds=True,
                )
                try:
                    screen = PtyScreen(master_fd)

                    # 1. arteltui opens directly on Kanban; Esc enters the multi-project main overview.
                    screen.wait_for("startup kanban board", lambda f: "КАНБАН ЗАДАЧ" in f)
                    screen.send("\x1b")
                    frame = screen.wait_for(
                        "multi-project main overview",
                        lambda f: (
                            "Вопросы владельцу: 1 | Блокировки: 1" in f
                            and "[Вопрос] [Бета]" in f
                            and "[Блокировка] [Дельта]" in f
                            and "Гамма (пуст)" in f
                            and "Реализовать движок обработки" in f
                            and "Разработка движка" in f
                            and "gemini-pro-orchestrator-neon" in f
                            and "ток:600 (неполн.)" in f
                            and "ток:н/д (неполн.)" in f
                            and "ОЧЕРЕДЬ (1)" in f
                            and "Вторая задача в очереди Альфы" in f
                            and "▸ ЗАВЕРШЁННЫЕ (2)" in f
                        ),
                    )
                    assert "Подготовить базовый модуль" not in frame, "completed requests must be collapsed by default"
                    assert "Проверить отчёт с ревью" not in frame, "completed requests must be collapsed by default"

                    # 2. Open question -> verify options & exact recommendation inside its section -> jump to request -> return preserving context.
                    screen.send("\r")
                    q_frame = screen.wait_for(
                        "question detail with options and recommendation",
                        lambda f: (
                            "ВОПРОС ВЛАДЕЛЬЦУ" in f
                            and "Какой формат отчёта использовать?" in f
                            and 'Отображение: внешние кавычки "…"' in f
                            and '1. "Компактный JSON" [рекомендовано]' in f
                            and "bash: --choice='Компактный JSON'" in f
                            and '2. "Подробный Markdown"' in f
                            and "Рекомендация:" in f
                        ),
                    )
                    rec_idx = q_frame.index("Рекомендация:")
                    rec_section = q_frame[rec_idx:rec_idx + 200]
                    assert '"Компактный JSON"' in rec_section, f"recommendation text missing under Рекомендация::\n{rec_section}"
                    screen.send("\r")
                    screen.wait_for(
                        "linked request detail from question",
                        lambda f: (
                            "ДЕТАЛИ ЗАПРОСА" in f
                            and "Проект: Бета" in f
                            and "Отчётность проекта" in f
                        ),
                    )
                    screen.send("\x1b")
                    screen.wait_for("return from request to question", lambda f: "ВОПРОС ВЛАДЕЛЬЦУ" in f)
                    screen.send("\x1b")
                    screen.wait_for("return to main with preserved question focus", lambda f: "> [Вопрос] [Бета]" in f)

                    # 3. Inspect blocker -> jump to blocked request -> return.
                    screen.send("\x1b[B")
                    screen.wait_for("blocker selected", lambda f: "> [Блокировка] [Дельта]" in f)
                    screen.send("\r")
                    screen.wait_for(
                        "blocker detail with reason and channel notice",
                        lambda f: (
                            "БЛОКИРОВКА" in f
                            and "ошибка подготовки адаптера" in f
                            and "Сообщение демона в канале:" in f
                        ),
                    )
                    screen.send("\r")
                    screen.wait_for("linked blocked request detail", lambda f: "ДЕТАЛИ ЗАПРОСА" in f and "Проект: Дельта" in f)
                    screen.send("\x1b")
                    screen.wait_for("return to blocker detail", lambda f: "БЛОКИРОВКА" in f)
                    screen.send("\x1b")
                    screen.wait_for("return to main from blocker", lambda f: "ВНИМАНИЕ ПО ВСЕМ ПРОЕКТАМ" in f)

                    # 4. Expand completed requests -> inspect both "Время и ревью" reports (2-round revmux + no-review) against CLI -> return & collapse.
                    cli_done_req = self.cli("stats", "request", "--request", self.done_req)
                    cli_done_rev_req = self.cli("stats", "request", "--request", self.done_rev_req)
                    cli_done_rev_reviews = self.cli("stats", "reviews", "--request", self.done_rev_req)

                    screen.send("c")
                    screen.wait_for("expanded completed section", lambda f: "▾ ЗАВЕРШЁННЫЕ (2)" in f and "Подготовить базовый модуль" in f and "Проверить отчёт с ревью" in f)
                    screen.send("G")
                    screen.wait_for("no-review completed request selected", lambda f: "> [Альфа] Подготовить базовый модуль" in f)
                    screen.send("\r")
                    screen.wait_for(
                        "completed request summary",
                        lambda f: (
                            "Краткий итог и результат:" in f
                            and "Готов базовый модуль" in f
                            and "только локальная поставка" in f
                        ),
                    )
                    # Open "Время и ревью" for no-review completed request via 't' and verify CLI parity.
                    # The request has no decisions, so the question timeline states their absence.
                    want_no_rev_acp_tok = cli_done_req["usage"]["total_tokens"]["total"]
                    screen.send("t")
                    screen.wait_for(
                        "no-review Время и ревью report matching CLI",
                        lambda f: (
                            "ВРЕМЯ И РЕВЬЮ" in f
                            and f"Токены ACP: {want_no_rev_acp_tok}" in f
                            and "Токены revmux (отдельно): — (0 раундов)" in f
                            and "Внешнее ревью: не требуется · раундов: 0" in f
                            and "Работа ACP (без ревью):" in f
                            and "Вопросов владельцу в этом запросе не задавали." in f
                            and "• Вопрос" not in f
                        ),
                    )
                    screen.send("\x1b")
                    screen.wait_for("return from no-review report to ViewRequest", lambda f: "ДЕТАЛИ ЗАПРОСА" in f and "Готов базовый модуль" in f)
                    screen.send("\x1b")
                    screen.wait_for("back to main preserving no-review done selection", lambda f: "> [Альфа] Подготовить базовый модуль" in f)

                    # Move up to 2-round revmux completed request, open ViewRequest -> 't' -> verify full single-screen CLI parity.
                    screen.send("\x1b[A")
                    screen.wait_for("revmux completed request selected", lambda f: "> [Бета] Проверить отчёт с ревью" in f)
                    screen.send("\r")
                    screen.wait_for("revmux request detail", lambda f: "ДЕТАЛИ ЗАПРОСА" in f and "Готов модуль с ревью" in f)
                    want_rev_acp_tok = cli_done_rev_req["usage"]["total_tokens"]["total"]
                    want_rev_revmux_tok = cli_done_rev_reviews["revmux"]["tokens"]["total"]
                    want_rework = cli_done_rev_req["quality"]["rework_returns"]
                    screen.send("t")
                    screen.wait_for(
                        "2-round revmux Время и ревью single-screen CLI parity",
                        lambda f: (
                            "ВРЕМЯ И РЕВЬЮ" in f
                            and f"Токены ACP: {want_rev_acp_tok}" in f
                            and f"Токены revmux (отдельно): {want_rev_revmux_tok} (2/2 раунд.)" in f
                            and f"всего возвратов в разработку {want_rework}" in f
                            and "Раунд 1 (hybrid): есть замечания · блок. замечаний: 1" in f
                            and "Между раундами 1 и 2 (ACP):" in f
                            and "Раунд 2 (hybrid-final): пройдено · блок. замечаний: 0" in f
                            and "После раунда 2 (ACP):" in f
                        ),
                    )
                    screen.send("\x1b")
                    screen.wait_for("return from revmux report to ViewRequest", lambda f: "ДЕТАЛИ ЗАПРОСА" in f and "Готов модуль с ревью" in f)
                    screen.send("\x1b")
                    screen.wait_for("back to main preserving revmux done selection", lambda f: "> [Бета] Проверить отчёт с ревью" in f)
                    screen.send("c")
                    screen.wait_for("collapsed completed section again", lambda f: "▸ ЗАВЕРШЁННЫЕ (2)" in f)

                    # 5. Resize PTY to 58x18 and verify both attention counts remain visible without overflow.
                    set_pty_winsize(slave_fd, 18, 58)
                    os.kill(proc.pid, signal.SIGWINCH)
                    narrow = screen.wait_for(
                        "narrow 58x18 resized render",
                        lambda f: (
                            "Вопросы: 1" in f
                            and "Блокировки: 1" in f
                            and all(len(line.rstrip()) <= 58 for line in f.splitlines())
                        ),
                    )
                    for line in narrow.splitlines():
                        assert len(line.rstrip()) <= 58, f"resized line exceeded 58 cols ({len(line.rstrip())}): {line!r}"
                    set_pty_winsize(slave_fd, 32, 120)
                    os.kill(proc.pid, signal.SIGWINCH)
                    screen.wait_for("restored wide render", lambda f: "Реализовать движок обработки" in f)

                    # 6. Select Project Alpha's active request, answer Project Beta externally via CLI,
                    #    and verify live auto-refresh without losing selection on Project Alpha!
                    screen.send("g")
                    screen.wait_for("top attention selected", lambda f: "> [Вопрос] [Бета]" in f)
                    screen.send("\t")
                    screen.wait_for("feed focused", lambda f: "> [" in f and "АКТИВНЫЕ" in f)

                    # Project Beta's active request is waiting for an owner decision. Its
                    # «Время и ревью» report must mark that question by identifier as an
                    # ask without an answer, name it as open with its wait up to the
                    # snapshot, and not render the question text, which carries an
                    # injected OSC escape.
                    for _ in range(8):
                        if "> [Бета] Выбрать формат отчёта Беты" in screen.latest_frame_plain():
                            break
                        screen.send("\x1b[B")
                        time.sleep(0.08)
                        screen.pump(0.05)
                    screen.wait_for("beta waiting request selected", lambda f: "> [Бета] Выбрать формат отчёта Беты" in f)
                    screen.send("\r")
                    screen.wait_for("beta request detail", lambda f: "ДЕТАЛИ ЗАПРОСА" in f and
                                    "Вопрос владельцу (коорд)" in f and "Какой формат отчёта использовать?" in f)
                    beta_dec = self.cli("requests", "decisions", "--request", self.beta_ask)["items"][0]
                    assert beta_dec_id == beta_dec["id"] and not beta_dec.get("answered_at"), beta_dec
                    screen.send("t")
                    beta_report = screen.wait_for(
                        "beta Время и ревью with open question",
                        lambda f: (
                            "ВРЕМЯ И РЕВЬЮ" in f
                            and f"Вопрос {beta_dec_id[:8]}: запрошен" in f
                            and "· ответа нет" in f
                            and "Вопросы владельцу: 1 · с ответом 0 · открыто 1" in f
                            and re.search(r"Открыты на снимок \d\d:\d\d:\d\d: " + re.escape(beta_dec_id[:8]) + r" \(ожидание ", f)
                        ),
                    )
                    # One dated event only: the ask. An unanswered question has no answer mark.
                    assert beta_report.count(f"Вопрос {beta_dec_id[:8]}:") == 1, beta_report
                    assert f"Вопрос {beta_dec_id[:8]}: ответ" not in beta_report, beta_report
                    assert "Какой формат отчёта использовать" not in beta_report, "question text leaked into report"
                    assert "Компактный JSON" not in beta_report, "option text leaked into report"
                    screen.send("\x1b")
                    screen.wait_for("back from beta report to ViewRequest", lambda f: "ДЕТАЛИ ЗАПРОСА" in f and "Выбрать формат отчёта Беты" in f)
                    screen.send("\x1b")
                    screen.wait_for("back to main preserving beta selection", lambda f: "> [Бета] Выбрать формат отчёта Беты" in f)
                    screen.send("g")
                    screen.wait_for("top attention selected again", lambda f: "> [Вопрос] [Бета]" in f)
                    screen.send("\t")
                    screen.wait_for("feed focused again", lambda f: "> [" in f and "АКТИВНЫЕ" in f)

                    # Navigate until Project Alpha's active request is highlighted.
                    for _ in range(5):
                        if "> [Альфа] Реализовать движок обработки" in screen.latest_frame_plain():
                            break
                        screen.send("\x1b[B")
                        time.sleep(0.08)
                        screen.pump(0.05)
                    screen.wait_for("alpha active request selected", lambda f: "> [Альфа] Реализовать движок обработки" in f)

                    # Also verify opening "Время и ревью" on an active ongoing request and returning without losing selection.
                    screen.send("\r")
                    screen.wait_for("alpha active request detail", lambda f: "ДЕТАЛИ ЗАПРОСА" in f and
                                    "разраб" in f and "ход запущен" in f and "Нет подробностей от адаптера" in f)
                    screen.send("t")
                    screen.wait_for(
                        "active ongoing request Время и ревью",
                        lambda f: (
                            "ВРЕМЯ И РЕВЬЮ" in f
                            and "выполняется" in f
                            and "Внешнее ревью: не требуется · раундов: 0" in f
                            and "Вопросов владельцу в этом запросе не задавали." in f
                        ),
                    )
                    screen.send("\x1b")
                    screen.wait_for("back from active report to ViewRequest", lambda f: "ДЕТАЛИ ЗАПРОСА" in f and "Реализовать движок обработки" in f)
                    screen.send("\x1b")
                    screen.wait_for("back from active ViewRequest preserving alpha selection", lambda f: "> [Альфа] Реализовать движок обработки" in f)

                    self.cli("requests", "answer", "--request", self.beta_ask,
                             "--decision", beta_dec_id, "--choice", "Компактный JSON")

                    after_answer = screen.wait_for(
                        "live refresh after external answer keeping alpha selection",
                        lambda f: (
                            "Вопросы владельцу: 0 | Блокировки: 1" in f
                            and "> [Альфа] Реализовать движок обработки" in f
                        ),
                    )
                    assert "[Вопрос] [Бета]" not in after_answer

                    before_quit = self.cli("stats", "project", "--project", self.projects["alpha"])["live"]["running"]
                    assert len(before_quit) == 1, before_quit
                    screen.send("q")
                    rc = proc.wait(timeout=5)
                    assert rc == 0, f"arteltui exited with {rc}"
                    screen.pump(0.1)

                    after_quit = self.cli("stats", "project", "--project", self.projects["alpha"])["live"]["running"]
                    assert [turn["claim_id"] for turn in after_quit] == [before_quit[0]["claim_id"]], after_quit
                    queued = self.cli("stats", "request", "--request", self.alpha_queue)
                    assert any(item["request_id"] == self.alpha_queue for item in queued["live"]["queued"]), queued["live"]

                    raw_bytes = bytes(screen.raw)
                    assert b"\x1b[?25h" in raw_bytes and b"\x1b[?1049l" in raw_bytes, "missing terminal restore escape sequences"
                    assert b"\x1b]0;INJECTED_OSC\x07" not in raw_bytes, "raw OSC sequence from untrusted data leaked to PTY"
                    assert secret_token.encode("utf-8") not in raw_bytes, "owner bearer token leaked to PTY"

                    restored_termios = termios.tcgetattr(slave_fd)
                    assert restored_termios == orig_termios, f"full termios not restored:\norig={orig_termios}\nrestored={restored_termios}"

                    self.check_daemon_restart(master_fd, slave_fd, daemon_proc)

                finally:
                    if proc.poll() is None:
                        proc.terminate()
                        try:
                            proc.wait(timeout=5)
                        except subprocess.TimeoutExpired:
                            proc.kill()
                            proc.wait(timeout=5)
            finally:
                self.hold_file.unlink(missing_ok=True)
                os.close(master_fd)
                os.close(slave_fd)

    def check_daemon_restart(self, master_fd, slave_fd, daemon_proc):
        args = [str(BIN / "arteltui"), "--endpoint", self.endpoint, "--token-file", str(self.token), "--refresh", "200ms"]
        with subprocess.Popen(args, stdin=slave_fd, stdout=slave_fd, stderr=slave_fd, env=self.env, close_fds=True) as proc:
            try:
                screen = PtyScreen(master_fd)
                screen.wait_for("startup kanban before daemon restart", lambda f: "КАНБАН ЗАДАЧ" in f)
                screen.send("\x1b")
                screen.wait_for("main overview before daemon restart", lambda f: "Реализовать движок обработки" in f)
                screen.send("\t")
                for _ in range(5):
                    screen.pump()
                    if "> [Альфа] Реализовать движок обработки" in screen.latest_frame_plain():
                        break
                    screen.send("\x1b[B")
                screen.wait_for("selected active request before restart",
                                lambda f: "> [Альфа] Реализовать движок обработки" in f)
                screen.send("\r")
                screen.wait_for("active request before daemon restart",
                                lambda f: "ДЕТАЛИ ЗАПРОСА" in f and "ход запущен" in f)
                listen = self.endpoint.removeprefix("https://")
                daemon_proc.terminate()
                assert daemon_proc.wait(timeout=10) == 0
                screen.wait_for("real daemon offline", lambda f: "Связь потеряна" in f and "последний снимок в " in f)
                with self.daemon(configured=False, listen=listen):
                    screen.wait_for("real daemon reconnected", lambda f: "ДЕТАЛИ ЗАПРОСА" in f and "Свежие" in f
                                    and "ход запущен" not in f and "Состояние уточняется" not in f)
                    screen.send("q")
                    assert proc.wait(timeout=5) == 0
            finally:
                if proc.poll() is None:
                    proc.kill()


def load_slot_snapshots():
    proc = subprocess.run(
        ["go", "test", "./internal/store", "-count=1", "-v", "-run", "^TestViewRequestResearchSlotSnapshots$"],
        cwd=ROOT, env={**os.environ, "GOPROXY": "off", "ARTEL_TUI_SLOT_SNAPSHOTS": "1"},
        capture_output=True, text=True, timeout=60,
    )
    assert proc.returncode == 0, proc.stdout + proc.stderr
    records = [json.loads(line.split("view-request-snapshot ", 1)[1])
               for line in proc.stdout.splitlines() if "view-request-snapshot " in line]
    return {entry["step"]: entry for entry in records}


class SlotProjectionServer(ThreadingHTTPServer):
    def __init__(self, snapshots):
        super().__init__(("127.0.0.1", 0), SlotProjectionHandler)
        self.snapshots = snapshots
        self.request_id = snapshots["ready"]["request"]["id"]
        self.step = "ready"
        self.hold_backoff = False
        self.delayed_metrics = threading.Event()
        self.delayed_at = None
        self.release_metrics = threading.Event()
        self.methods = set()
        self.overview_step = ""
        self.request_hits = 0
        self.metrics_hits = 0


class SlotProjectionHandler(BaseHTTPRequestHandler):
    def log_message(self, *_):
        pass

    def parse_request(self):
        parsed = super().parse_request()
        if parsed:
            self.server.methods.add(self.command)
        return parsed

    def do_GET(self):
        server = self.server
        step = server.step
        if step == "offline":
            self.close_connection = True
            return
        snapshot = server.snapshots[step]
        path = self.path.split("?", 1)[0]
        if path == "/v1/overview":
            server.overview_step = step
            payload = snapshot["overview"]
        elif path == "/v1/kanban/tasks":
            payload = {"as_of": snapshot["overview"].get("as_of", ""), "projects": [], "tasks": []}
        elif path == f"/v1/stats/requests/{server.request_id}":
            server.metrics_hits += 1
            if step == "backoff" and server.hold_backoff:
                server.delayed_at = time.monotonic()
                server.delayed_metrics.set()
                server.release_metrics.wait(timeout=10)
            payload = snapshot["metrics"]
        elif path == f"/acp/v1/requests/{server.request_id}":
            server.request_hits += 1
            payload = snapshot["request"]
        elif path == f"/acp/v1/requests/{server.request_id}/cards":
            payload = snapshot["cards"]
        elif path == "/acp/v1/events":
            payload = {"items": [], "has_more": False, "next_after": 0}
        elif path == "/acp/v1/stream":
            self.send_response(200)
            self.send_header("Content-Type", "text/event-stream")
            self.end_headers()
            return
        else:
            payload = {"items": [], "next_after": 0}
        raw = json.dumps(payload).encode()
        try:
            self.send_response(200)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(raw)))
            self.end_headers()
            self.wfile.write(raw)
        except (BrokenPipeError, ConnectionResetError):
            pass


def run_research_slot_replay(root):
    # Replay real projections to control response order independently of scheduler timing.
    # A previous queue response must never replace a newly displayed setup or running turn.
    snapshots = load_slot_snapshots()
    token_file = root / "projection.token"
    token_file.touch(mode=0o600)
    token_file.write_text(secrets.token_hex(32) + "\n", encoding="utf-8")
    master, slave = pty.openpty()
    try:
        set_pty_winsize(slave, 30, 78)
        with SlotProjectionServer(snapshots) as server:
            tls = fixture_tls(server.socket)
            server.socket = tls.wrap_socket(server.socket, server_side=True, do_handshake_on_connect=False)
            thread = threading.Thread(target=server.serve_forever)
            thread.start()
            endpoint = f"https://127.0.0.1:{server.server_port}"
            try:
                with subprocess.Popen(
                    [str(BIN / "arteltui"), "--endpoint", endpoint, "--token-file", str(token_file), "--refresh", "200ms"],
                    stdin=slave, stdout=slave, stderr=slave, env={
                        "HOME": str(root / "owner-home"), "TERM": "xterm-256color", "LANG": "C.UTF-8",
                    },
                ) as proc:
                    try:
                        verify_slot_projection_screen(PtyScreen(master), server)
                        assert proc.wait(timeout=5) == 0
                    finally:
                        if proc.poll() is None:
                            proc.kill()
            finally:
                server.release_metrics.set()
                server.shutdown()
                thread.join(timeout=5)
            assert server.methods == {"GET"}, server.methods
    finally:
        os.close(master)
        os.close(slave)


def verify_slot_projection_screen(screen, server):
    screen.wait_for("startup narrow kanban before main", lambda f: "ЗАДАЧИ" in f)
    screen.send("\x1b")
    screen.wait_for("request on main", lambda f: "Запрос при занятом слоте" in f)
    screen.send("\r")
    ready = screen.wait_for("ready even with no free slot", lambda f: "Готово к запуску" in f
                            and "причина задержки неизвестна" in f)
    assert "исследование" not in ready.lower(), ready
    verify_unlisted_ready(screen, server)
    server.step = "backoff"
    screen.wait_for("retry timestamp", lambda f: "Задержка повтора подготовки" in f and "повтор после" in f)
    server.hold_backoff = True
    screen.wait_for("retry time elapsed", lambda f: "ожидается обновление" in f)
    assert server.delayed_metrics.wait(timeout=5), "no retry read to delay"
    server.step = "setup"
    remaining = server.delayed_at + 4.0 - time.monotonic()
    setup = screen.wait_for("setup before the held queue read can time out", lambda f: "коорд · подготовка" in f,
                            timeout=remaining)
    assert not server.release_metrics.is_set(), "the old queue must still be held when setup first appears"
    assert "Задержка повтора" not in setup and "Готово к запуску" not in setup, setup
    server.release_metrics.set()
    server.step = "running"
    running = screen.wait_for("running with a confirmed launch", lambda f: "ход запущен" in f
                              and "сообщено о запуске, исход неизвестен" in f)
    assert "Задержка повтора" not in running and "Готово к запуску" not in running, running
    server.step = "offline"
    offline = screen.wait_for("connection lost with last snapshot time", lambda f: "Связь потеряна" in f
                             and "последний снимок в " in f)
    assert "сообщено о запуске" not in offline, offline
    server.step = "new-running"
    recovered = screen.wait_for("fresh attempt without previous activity", lambda f: "ход запущен" in f
                               and "Нет подробностей от адаптера" in f)
    assert "сообщено о запуске" not in recovered and "Связь потеряна" not in recovered, recovered
    verify_unlisted_in_progress(screen, server)
    screen.send("q")


def verify_unlisted_ready(screen, server):
    server.step = "ready-50"
    screen.wait_for("ready as the 50th row", lambda f: server.overview_step == "ready-50" and "Готово к запуску" in f)
    server.step = "ready-51"
    screen.wait_for("ready outside truncated queue", lambda f: "показана часть очереди" in f
                    and "Готово к запуску" in f and "причина задержки неизвестна" in f)

    requests, metrics = server.request_hits, server.metrics_hits
    screen.send("r")
    screen.wait_for("manual refresh of unlisted request and metrics", lambda f: server.request_hits > requests
                    and server.metrics_hits > metrics and "Готово к запуску" in f)

    server.step = "offline"
    offline = screen.wait_for("unlisted queue offline", lambda f: "Связь потеряна" in f)
    assert "Готово к запуску" not in offline, offline
    server.step = "ready-51"
    screen.wait_for("unlisted queue refreshed after reconnect", lambda f: "Свежие" in f
                    and "Готово к запуску" in f and "причина задержки неизвестна" in f)


def verify_unlisted_in_progress(screen, server):
    server.step = "open-priority"
    screen.wait_for("coordinator in priority tier with latest action", lambda f: "коорд · ход запущен" in f
                    and "Чтение · сообщено о завершении" in f)
    server.step = "open-truncated"
    screen.wait_for("developer queue outside ordinary in-progress tier", lambda f:
                    "разраб · Разработка · Готово к запуску" in f
                    and "Чтение · сообщено о завершении" not in f and "Сейчас выполняется:" not in f)
    reads = server.request_hits, server.metrics_hits
    screen.send("r")
    screen.wait_for("manually refreshed developer queue", lambda f: server.request_hits > reads[0]
                    and server.metrics_hits > reads[1] and "разраб · Разработка · Готово к запуску" in f)
    server.step = "developer"
    active = screen.wait_for("developer returned in priority tier", lambda f: "разраб · Разработка" in f
                             and "ход запущен" in f)
    assert "Готово к запуску" not in active and "Чтение · сообщено о завершении" not in active, active


class GetOnlyAuditProxy(ThreadingHTTPServer):
    daemon_threads = True

    def __init__(self, target_endpoint):
        parsed = urlparse(target_endpoint)
        self.target_host = parsed.hostname
        self.target_port = parsed.port
        self.methods = set()
        self.paths = []
        self.full_paths = []
        self.lock = threading.Lock()
        super().__init__(("127.0.0.1", 0), GetOnlyAuditHandler)
        tls = fixture_tls(self.socket, (self.target_host, self.target_port))
        self.socket = tls.wrap_socket(self.socket, server_side=True, do_handshake_on_connect=False)


class GetOnlyAuditHandler(BaseHTTPRequestHandler):
    def log_message(self, *_):
        pass

    def parse_request(self):
        parsed = super().parse_request()
        if parsed:
            with self.server.lock:
                self.server.methods.add(self.command)
                self.server.paths.append(self.path.split("?", 1)[0])
                self.server.full_paths.append(self.path)
        return parsed

    def do_GET(self):
        path = self.path.split("?", 1)[0]
        if path == "/acp/v1/stream":
            self.send_response(200)
            self.send_header("Content-Type", "text/event-stream")
            self.end_headers()
            return
        conn = VerifiedHTTPSConnection(self.server.target_host, self.server.target_port, timeout=10)
        try:
            headers = {}
            for name in ("Authorization", "Accept"):
                val = self.headers.get(name)
                if val is not None:
                    headers[name] = val
            conn.request("GET", self.path, headers=headers)
            resp = conn.getresponse()
            body = resp.read()
            self.send_response(resp.status)
            ctype = resp.getheader("Content-Type")
            if ctype:
                self.send_header("Content-Type", ctype)
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)
        except (BrokenPipeError, ConnectionResetError):
            pass
        finally:
            conn.close()


def run_kanban_acceptance(root):
    # Live end-to-end Kanban acceptance against real arteld, artelctl, Git worktree,
    # and arteltui in a PTY behind a GET-only auditing proxy.
    kroot = root / "kanban-e2e"
    kroot.mkdir(mode=0o700)
    app = TuiAcceptance(kroot)
    app.bootstrap_projects()

    with app.daemon(configured=True):
        req_a = app.cli(
            "requests", "create",
            "--project", app.projects["alpha"],
            "--goal", "Активная работа А для живого канбана",
        )["id"]

        # Wait until req_a developer has its verified worktree ready and card in development.
        app.wait_until(
            "req_a developer running",
            lambda: any(
                item["request_id"] == req_a and item["role"] == "developer"
                for item in app.cli("stats", "project", "--project", app.projects["alpha"])["live"]["running"]
            ),
            timeout=20.0,
        )
        ws_a = app.wait_until(
            "req_a workspace ready",
            lambda: (lambda w: w if w and w.get("state") == "ready" else None)(
                app.cli("requests", "show", "--request", req_a).get("workspace")
            ),
            timeout=15.0,
        )
        ws_dir = Path(ws_a["path"])
        assert ws_dir.is_dir(), ws_dir

        # Second ordinary request in the same limit-1 project stays in Ожидание (cardless).
        req_b = app.cli(
            "requests", "create",
            "--project", app.projects["alpha"],
            "--goal", "Ожидающая работа Б",
        )["id"]
        assert req_a and req_b and req_a != req_b

        with GetOnlyAuditProxy(app.endpoint) as proxy:
            proxy_thread = threading.Thread(target=proxy.serve_forever)
            proxy_thread.start()
            proxy_endpoint = f"https://127.0.0.1:{proxy.server_port}"
            master_fd, slave_fd = pty.openpty()
            try:
                set_pty_winsize(slave_fd, 32, 130)
                with subprocess.Popen(
                    [str(BIN / "arteltui"), "--endpoint", proxy_endpoint, "--token-file", str(app.token), "--refresh", "200ms"],
                    stdin=slave_fd, stdout=slave_fd, stderr=slave_fd,
                    env=app.env, close_fds=True,
                ) as proc:
                    try:
                        screen = PtyScreen(master_fd)

                        # 1. arteltui opens directly on Kanban without pressing 'b', hiding empty Поставка.
                        startup_kanban = screen.wait_for(
                            "startup kanban tasks with active card and waiting request",
                            lambda f: (
                                "КАНБАН ЗАДАЧ" in f
                                and "Ожидание (1)" in f
                                and "Разработка (1)" in f
                                and "Разработка движка" in f
                            ),
                        )
                        assert "Поставка" not in startup_kanban, startup_kanban

                        # 2. Move right to Разработка (req_a card) and open Request details via Enter.
                        assert "Поставлено" not in startup_kanban, (
                            f"locally closed tasks must not be labeled Поставлено:\n{startup_kanban}"
                        )
                        screen.send("\x1b[C")
                        screen.wait_for(
                            "req_a card highlighted",
                            lambda f: bool(re.search(r"▸ #\d+ Разработка движка", f)),
                        )
                        screen.send("\r")
                        screen.wait_for(
                            "req_a request detail with clean files",
                            lambda f: (
                                "ДЕТАЛИ ЗАПРОСА" in f
                                and "Изменённые файлы рабочей копии:" in f
                                and "Изменений относительно базы нет" in f
                            ),
                        )

                        # 3. Write an uncommitted file in the verified worktree -> refresh -> visible!
                        live_file = ws_dir / "kanban_live_probe.txt"
                        live_file.write_text("uncommitted edit\n", encoding="utf-8")
                        screen.send("r")
                        screen.wait_for(
                            "uncommitted worktree file visible in ViewRequest",
                            lambda f: "kanban_live_probe.txt" in f,
                        )

                        # 4. Revert (remove) file -> refresh -> disappears!
                        live_file.unlink()
                        screen.send("r")
                        screen.wait_for(
                            "reverted file disappeared from ViewRequest",
                            lambda f: "Изменений относительно базы нет" in f and "kanban_live_probe.txt" not in f,
                        )

                        # 5. Existing report 't' works from Kanban-opened ViewRequest, and Esc restores everything.
                        screen.send("t")
                        screen.wait_for("report accessible from kanban detail", lambda f: "ВРЕМЯ И РЕВЬЮ" in f)
                        screen.send("\x1b")
                        screen.wait_for("back to ViewRequest", lambda f: "ДЕТАЛИ ЗАПРОСА" in f)
                        screen.send("\x1b")
                        screen.wait_for(
                            "back to Kanban preserving Разработка selection",
                            lambda f: "КАНБАН ЗАДАЧ" in f and bool(re.search(r"▸ #\d+ Разработка движка", f)),
                        )
                        screen.send("\x1b")
                        screen.wait_for("back to overview", lambda f: "ВНИМАНИЕ ПО ВСЕМ ПРОЕКТАМ" in f)

                        # 6. Narrow terminal (58x24) single-column Kanban mode with neighbor strip.
                        set_pty_winsize(slave_fd, 24, 58)
                        os.kill(proc.pid, signal.SIGWINCH)
                        screen.send("t")
                        narrow = screen.wait_for(
                            "narrow single-column kanban tasks",
                            lambda f: (
                                "ЗАДАЧИ" in f
                                and "│" in f
                                and all(len(line.rstrip()) <= 58 for line in f.splitlines())
                            ),
                        )
                        for line in narrow.splitlines():
                            assert len(line.rstrip()) <= 58, f"narrow kanban exceeded 58 cols: {line!r}"

                        # 7. Flow metrics screen (f -> summary -> Enter list -> Enter unit -> Esc back).
                        set_pty_winsize(slave_fd, 28, 110)
                        os.kill(proc.pid, signal.SIGWINCH)
                        screen.send("\x1b")
                        screen.wait_for("back to overview before flow", lambda f: "Artel — обзор всех проектов" in f)
                        cli_flow = app.cli("stats", "flow", "--project", app.projects["alpha"])
                        screen.send("f")
                        screen.wait_for(
                            "flow summary rendered matching CLI WIP",
                            lambda f: "Поток ·" in f and f"WIP: {cli_flow['summary']['wip']}" in f,
                        )
                        screen.send("\r")
                        screen.wait_for("flow WIP list rendered", lambda f: "Список: wip" in f)
                        screen.send("\r")
                        screen.wait_for("flow unit history rendered", lambda f: "Задача " in f and "Попытки" in f)
                        screen.send("\x1b")
                        screen.wait_for("back to flow WIP list", lambda f: "Список: wip" in f)
                        screen.send("\x1b")
                        screen.wait_for("back to flow summary", lambda f: "Поток ·" in f)
                        screen.send("\x1b")
                        screen.wait_for("back to overview after flow", lambda f: "Artel — обзор всех проектов" in f)

                        # 8. Compact 80x8 PTY z/я closed-task filter toggle (7д <-> все) and zero POSTs.
                        set_pty_winsize(slave_fd, 8, 80)
                        os.kill(proc.pid, signal.SIGWINCH)
                        screen.send("t")
                        compact_7d = screen.wait_for(
                            "80x8 kanban with 7д closed filter hint",
                            lambda f: "Закр.:7д" in f and "z закр:7д" in f,
                        )
                        for line in compact_7d.splitlines():
                            assert len(line.rstrip()) <= 80, f"80x8 kanban line exceeded 80 cols: {line!r}"
                        screen.send("z")
                        screen.wait_for(
                            "80x8 kanban switched to Закрытые: все via z",
                            lambda f: "Закр.:все" in f and "z закр:все" in f,
                        )
                        screen.send("я")
                        screen.wait_for(
                            "80x8 kanban switched back to 7д via Cyrillic я",
                            lambda f: "Закр.:7д" in f and "z закр:7д" in f,
                        )

                        screen.send("q")
                        assert proc.wait(timeout=5) == 0
                    finally:
                        if proc.poll() is None:
                            proc.kill()
                        if app.hold_file.exists():
                            app.hold_file.unlink()
            finally:
                os.close(master_fd)
                os.close(slave_fd)
                proxy.shutdown()
                proxy_thread.join(timeout=5)

            assert proxy.methods == {"GET"}, f"non-GET methods observed: {proxy.methods}"
            assert "/v1/kanban/goals" not in proxy.paths, proxy.paths
            assert "/v1/kanban/tasks" in proxy.paths, proxy.paths
            assert any(p.startswith("/v1/kanban/tasks?") and "closed=recent" in p for p in proxy.full_paths), proxy.full_paths
            assert any(p.startswith("/v1/kanban/tasks?") and "closed=all" in p for p in proxy.full_paths), proxy.full_paths
            assert f"/v1/kanban/requests/{req_a}/files" in proxy.paths, proxy.paths
            assert any(p.startswith(f"/v1/stats/projects/{app.projects['alpha']}/flow") for p in proxy.paths), proxy.paths

            # Verify unified `artel` and `arteld` CLI metadata flags match and never touch state.
            arteld_ver = subprocess.check_output([str(BIN / "arteld"), "--version"], text=True, timeout=5).strip()
            artel_ver = subprocess.check_output([str(BIN / "artel"), "--version"], text=True, timeout=5).strip()
            assert arteld_ver.startswith("arteld ") and artel_ver.startswith("artel "), (arteld_ver, artel_ver)
            assert arteld_ver.split(" ", 1)[1] == artel_ver.split(" ", 1)[1], (arteld_ver, artel_ver)


TUI_GROUPS = ("overview", "research_slot", "kanban")


def _clone_bin_dir(src_bin: Path, dst_bin: Path):
    import shutil
    dst_bin.mkdir(mode=0o700, exist_ok=True)
    os.chmod(dst_bin, 0o700)
    for name in ("arteld", "artelctl", "arteltui", "artel", "tlsfixture"):
        src = src_bin / name
        if src.is_file():
            dst = dst_bin / name
            try:
                os.link(src, dst)
            except OSError:
                shutil.copy2(src, dst)


def _run_tui_parallel():
    from concurrent.futures import ThreadPoolExecutor, as_completed
    import shutil

    def run_one(group):
        bdir = Path(tempfile.mkdtemp(prefix=f"artel-tui-bin-{group}-")).resolve()
        try:
            _clone_bin_dir(BIN, bdir)
            child_env = dict(os.environ, ARTEL_TEST_BIN_DIR=str(bdir))
            p = subprocess.run(
                [sys.executable, "-B", __file__, "--group", group],
                env=child_env,
                stdout=subprocess.PIPE,
                stderr=subprocess.STDOUT,
                text=True,
                timeout=120,
            )
            return group, p.returncode, p.stdout
        finally:
            shutil.rmtree(bdir, ignore_errors=True)

    results = {}
    with ThreadPoolExecutor(max_workers=len(TUI_GROUPS)) as pool:
        futs = [pool.submit(run_one, g) for g in TUI_GROUPS]
        for fut in as_completed(futs):
            group, rc, out = fut.result()
            results[group] = (rc, out)
    failed = 0
    for group in TUI_GROUPS:
        rc, out = results[group]
        if rc != 0:
            sys.stderr.write(f"--- FAIL tui_acceptance --group {group} (rc={rc}) ---\n{out}\n")
            if failed == 0:
                failed = rc
    if failed != 0:
        raise SystemExit(failed)


def main():
    group = None
    if "--group" in sys.argv:
        idx = sys.argv.index("--group")
        group = sys.argv[idx + 1]
    if group is None and os.environ.get("E2E_JOBS", "").strip() != "1":
        _run_tui_parallel()
        print("tui acceptance: ok")
        return
    with tempfile.TemporaryDirectory(prefix="artel-tui-e2e-") as directory:
        root = Path(directory)
        os.chmod(root, 0o700)
        if group in (None, "all", "overview"):
            TuiAcceptance(root).run_scenario()
        if group in (None, "all", "research_slot"):
            run_research_slot_replay(root)
        if group in (None, "all", "kanban"):
            run_kanban_acceptance(root)
    print("tui acceptance: ok")


if __name__ == "__main__":
    main()
