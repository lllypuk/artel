"""Isolated PTY end-to-end acceptance for arteltui (Epic 9, step 1).

Observed failures protected by this acceptance check (not observable via CLI tests):
- Owner misses an open question or blocker in one project while another project is actively
  developing, or cannot see empty active projects alongside active/queued/collapsed-done work.
- Owner loses their selected request in the feed when an external CLI answer removes an
  attention item above it.
- Control/escape sequences in untrusted request/question text leak raw ANSI/OSC to the PTY,
  or owner credentials leak into terminal output.
- Exiting arteltui fails to restore raw TTY termios / alternate screen or interferes with
  the running daemon queue.
"""
from contextlib import contextmanager
import fcntl
import json
import os
from pathlib import Path
import pty
import re
import select
import signal
import struct
import subprocess
import sys
import tempfile
import termios
import time
import uuid

ROOT = Path(__file__).resolve().parents[2]
BIN = ROOT / "build/bin"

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
                    cli("move", "--card", card["id"], "--state", "done",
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

        for name in ("private", "owner-home", "tmp", "coord-home", "dev-home"):
            (root / name).mkdir(mode=0o700)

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

    def _init_repo(self, repo):
        subprocess.check_call(["git", "init", "-q"], cwd=repo, env=self.env, timeout=5)
        (repo / "README.md").write_text("base\n", encoding="utf-8")
        subprocess.check_call(["git", "add", "README.md"], cwd=repo, env=self.env, timeout=5)
        subprocess.check_call(
            ["git", "-c", "user.name=Owner", "-c", "user.email=owner@example.invalid", "commit", "-qm", "base"],
            cwd=repo, env=self.env, timeout=5,
        )

    @contextmanager
    def daemon(self, configured=True):
        args = [
            str(BIN / "arteld"),
            "--listen", "127.0.0.1:0",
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
                self.endpoint = "http://" + match[1]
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
                rec = self.cli("projects", "register", "--name", name, "--root", str(self.repos[slug]))
                self.projects[slug] = rec["id"]

        def profile_pair(mode):
            cmd = [sys.executable, "-B", str(self.agent_script), mode, str(self.hold_file)]
            return {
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

        # Step 1: fast-complete one request in Project Alpha so DoneRequests has 1 entry with summary.
        self._write_config({"alpha": profile_pair("done-fast")})
        with self.daemon(configured=True):
            done_req = self.cli("requests", "create", "--project", self.projects["alpha"],
                                "--goal", "Подготовить базовый модуль")["id"]
            self.wait_until("alpha done request", lambda: self.cli("requests", "show", "--request", done_req)["state"] == "done")
            self.done_req = done_req

        # Step 2: configure live multi-project scenario.
        self._write_config({
            "alpha": profile_pair("alpha-active"),
            "beta": profile_pair("beta-ask"),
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

        with self.daemon(configured=True):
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

                    # 1. Main overview across all projects simultaneously.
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
                            and "▸ ЗАВЕРШЁННЫЕ (1)" in f
                        ),
                    )
                    assert "Подготовить базовый модуль" not in frame, "completed requests must be collapsed by default"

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

                    # 4. Expand completed requests -> open completed request -> inspect summary -> return & collapse.
                    screen.send("c")
                    screen.wait_for("expanded completed section", lambda f: "▾ ЗАВЕРШЁННЫЕ (1)" in f and "Подготовить базовый модуль" in f)
                    screen.send("G")
                    screen.wait_for("completed request selected", lambda f: "> [Альфа] Подготовить базовый модуль" in f)
                    screen.send("\r")
                    screen.wait_for(
                        "completed request summary",
                        lambda f: (
                            "Краткий итог и результат:" in f
                            and "Готов базовый модуль" in f
                            and "только локальная поставка" in f
                        ),
                    )
                    screen.send("\x1b")
                    screen.wait_for("back to main before collapse", lambda f: "▾ ЗАВЕРШЁННЫЕ (1)" in f)
                    screen.send("c")
                    screen.wait_for("collapsed completed section again", lambda f: "▸ ЗАВЕРШЁННЫЕ (1)" in f)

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
                    # Navigate until Project Alpha's active request is highlighted.
                    for _ in range(5):
                        if "> [Альфа] Реализовать движок обработки" in screen.latest_frame_plain():
                            break
                        screen.send("\x1b[B")
                        time.sleep(0.08)
                        screen.pump(0.05)
                    screen.wait_for("alpha active request selected", lambda f: "> [Альфа] Реализовать движок обработки" in f)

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

                    # 7. Safe exit via 'q': verify exit 0, terminal restoration, zero secret/escape leaks, and intact queue.
                    screen.send("q")
                    rc = proc.wait(timeout=5)
                    assert rc == 0, f"arteltui exited with {rc}"
                    screen.pump(0.1)

                    raw_bytes = bytes(screen.raw)
                    assert b"\x1b[?25h" in raw_bytes and b"\x1b[?1049l" in raw_bytes, "missing terminal restore escape sequences"
                    assert b"\x1b]0;INJECTED_OSC\x07" not in raw_bytes, "raw OSC sequence from untrusted data leaked to PTY"
                    assert secret_token.encode("utf-8") not in raw_bytes, "owner bearer token leaked to PTY"

                    restored_termios = termios.tcgetattr(slave_fd)
                    assert restored_termios == orig_termios, f"full termios not restored:\norig={orig_termios}\nrestored={restored_termios}"

                    # Queue & active work on arteld remain completely unaffected after arteltui exits.
                    alpha_stats = self.cli("stats", "project", "--project", self.projects["alpha"])
                    assert len(alpha_stats["live"]["running"]) == 1, f"active dev turn disturbed: {alpha_stats['live']}"
                    assert self.cli("requests", "show", "--request", self.alpha_queue)["state"] == "todo"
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


def main():
    with tempfile.TemporaryDirectory(prefix="artel-tui-e2e-") as directory:
        root = Path(directory)
        os.chmod(root, 0o700)
        TuiAcceptance(root).run_scenario()
    print("tui acceptance: ok")


if __name__ == "__main__":
    main()
