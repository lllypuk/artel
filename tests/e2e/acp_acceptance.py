"""Submit work through the owner CLI to a real daemon and deterministic ACP adapters."""
from contextlib import contextmanager
import http.client
import json
import os
from pathlib import Path
import re
import select
import subprocess
import sys
import tempfile
import time
import uuid

ROOT = Path(__file__).resolve().parents[2]
BIN = ROOT / "build/bin"
AGENT = ROOT / "internal/acp/testdata/agent.py"


class Acceptance:
    def __init__(self, root):
        self.root = root
        self.repo = root / "repo"
        self.token = root / "private/owner.token"
        self.config = root / "private/acp.json"
        for name in ("repo", "private", "owner-home", "coordinator", "developer", "tmp"):
            (root / name).mkdir(mode=0o700)
        self.env = {"PATH": "/usr/bin:/bin", "HOME": str(root / "owner-home"),
                    "TMPDIR": str(root / "tmp"), "GIT_CONFIG_NOSYSTEM": "1"}
        self.git("init", "-q")
        (self.repo / "README.txt").write_text("base\n", encoding="utf-8")
        self.git("add", "README.txt")
        self.git("-c", "user.name=Owner", "-c", "user.email=owner@example.invalid", "commit", "-qm", "base")
        self.base_head = self.git("rev-parse", "HEAD").strip()
        self.base_branch = self.git("symbolic-ref", "--short", "HEAD").strip()

    def git(self, *args):
        return subprocess.check_output(["git", *args], cwd=self.repo, env=self.env, text=True, timeout=5)

    @contextmanager
    def daemon(self, configured=True):
        args = [BIN / "arteld", "--listen", "127.0.0.1:0", "--data-dir", self.root / "db",
                "--token-file", self.token]
        if configured:
            args.extend(["--acp-config", self.config])
        with subprocess.Popen(args, cwd=self.root, env=self.env, stdout=subprocess.PIPE, text=True) as process:
            try:
                assert select.select([process.stdout], [], [], 10)[0], "daemon startup timed out"
                line = process.stdout.readline().strip()
                match = re.fullmatch(r"arteld: listening (127\.0\.0\.1:[0-9]+)", line)
                assert match, line
                self.endpoint = "http://" + match[1]
                yield process
            finally:
                if process.poll() is None:
                    process.terminate()
                    try:
                        process.wait(timeout=10)
                    except subprocess.TimeoutExpired:
                        process.kill()
                        raise

    def bootstrap(self):
        with self.daemon(configured=False):
            conn = http.client.HTTPConnection(self.endpoint.removeprefix("http://"), timeout=5)
            try:
                conn.request("POST", "/v1/projects", json.dumps({"name": "ACP fixture", "root_path": str(self.repo)}),
                             {"Authorization": "Bearer " + self.token.read_text().strip(),
                              "Idempotency-Key": str(uuid.uuid4()), "Content-Type": "application/json"})
                response = conn.getresponse()
                assert response.status == 201, response.status
                self.project = json.load(response)["id"]
            finally:
                conn.close()
        command = [sys.executable, "-B", str(AGENT), "acceptance"]
        profiles = {role: {"command": command, "home": str(self.root / role), "model": model}
                    for role, model in (("coordinator", "gpt-6.2-astra"), ("developer", "gemini-pro-orchestrator-neon"))}
        profiles["coordinator"]["level"] = {"id": "reasoning_effort", "value": "high"}
        self.config.write_text(json.dumps({"artelctl": str(BIN / "artelctl"), "projects": {self.project: profiles}}))
        self.config.chmod(0o600)

    def cli(self, command, *args):
        # A fresh process exits after every call, including request creation.
        return json.loads(subprocess.check_output([BIN / "artelctl", "requests", command, "--endpoint", self.endpoint,
                                                   "--token-file", self.token, *args], env=self.env, timeout=5))

    def submit(self, goal):
        return self.cli("create", "--project", self.project, "--goal", goal)["id"]

    def items(self, command, request, *args):
        return self.cli(command, "--request", request, *args)["items"]

    def wait(self, request, read):
        deadline = time.monotonic() + 20
        while time.monotonic() < deadline:
            value = read()
            if value:
                return value
            time.sleep(0.1)
        raise AssertionError(f"request {request} timed out; channel: {self.items('channel', request)}")

    def workspace(self, request):
        ws = self.cli("show", "--request", request)["workspace"]
        assert ws is not None, f"missing workspace for {request}"
        return ws

    def turns(self, request):
        path = Path(self.workspace(request)["path"]) / ("fixture-turns-" + request)
        return [json.loads(line)[0] for line in path.read_text().splitlines()]

    def verify(self, request, label, owner_choice=False):
        result = self.wait(request, lambda: self.cli("result", "--request", request)["result"])
        outcome = self.cli("result", "--request", request)
        ws = outcome["workspace"]
        card, = self.items("cards", request)
        developer = card["id"]
        assert card["developer"] == developer and card["state"] == "done"
        shown = self.cli("show", "--request", request)
        assert shown["state"] == "done" and shown["workspace"] == ws
        assert ws["base_revision"] == self.base_head
        assert ws["branch"] == f"artel/request/{request}"
        assert ws["state"] == "ready" and Path(ws["path"]).is_dir()
        messages = self.items("channel", request)
        assert all(m["request_id"] == request for m in messages)
        assert [(m["author"], m["recipient"], m["text"]) for m in messages] == [
            (developer, "coordinator", "What value?"), ("coordinator", developer, label),
            ("coordinator", developer, "Review: add a final newline.")]
        history = self.items("transitions", request, "--card", developer)
        assert [(t["from"], t["to"], t["author"]) for t in history] == [
            ("planned", "development", developer), ("development", "review", developer),
            ("review", "development", developer), ("development", "review", developer),
            ("review", "done", "coordinator")]
        first, fixed = history[1]["revision"], history[3]["revision"]
        filename = f"{request}.txt"
        assert first != fixed and self.git("rev-parse", fixed + "^").strip() == first
        assert self.git("rev-parse", ws["branch"]).strip() == fixed
        assert self.git("show", first + ":" + filename) == label
        assert self.git("show", fixed + ":" + filename) == label + "\n"
        assert self.git("rev-list", "--count", f"{ws['base_revision']}..{fixed}", "--", filename).strip() == "2"
        assert self.git("rev-parse", "HEAD").strip() == self.base_head
        assert self.git("symbolic-ref", "--short", "HEAD").strip() == self.base_branch
        assert self.git("status", "--porcelain") == ""
        assert result["revision"] == card["revision"] == fixed and result["author"] == "coordinator"
        assert result["cards"] == [{"card_id": developer, "version": card["version"], "revision": fixed}]
        assert result["verification"] == f"verified {label} plus newline at {fixed}:{filename}"
        # Includes the returned card's second submission, even across a hard stop.
        turns = ["coordinator", developer, "coordinator", developer, "coordinator", developer, "coordinator"]
        assert self.turns(request) == (["coordinator"] if owner_choice else []) + turns
        return fixed

    def owner_questions(self):
        waiting = []
        for goal in ("Choose the first label", "Choose the second label"):
            request = self.submit(goal)
            decision, = self.wait(request, lambda: self.items("decisions", request))
            assert decision["request_id"] == request and decision["choice"] == ""
            assert decision["author"] == "coordinator" and decision["recipient"] == "owner"
            assert decision["question"] == "Which public label?" and decision["scope"] == "This request's output"
            assert decision["options"] == ["orchard", "grove"] and decision["recommendation"] == "orchard"
            waiting.append((request, decision))
        independent = self.submit("Publish a local label")
        self.verify(independent, "orchard")
        for request, decision in waiting:
            assert self.turns(request) == ["coordinator"] and self.items("cards", request) == []
            assert self.items("decisions", request) == [decision]
        request, decision = waiting[0]
        self.cli("answer", "--request", request, "--decision", decision["id"], "--choice", "grove")
        self.verify(request, "grove", owner_choice=True)
        answered, = self.items("decisions", request)
        assert answered["choice"] == "grove" and answered["answered_by"] == "owner"
        other, untouched = waiting[1]
        assert self.turns(other) == ["coordinator"] and self.items("decisions", other) == [untouched]
        assert self.items("cards", other) == []

    def run(self):
        self.bootstrap()
        with self.daemon() as process:
            self.verify(self.submit("Write a local label"), "orchard")
            request = self.submit("Recover the submitted label")
            ws = self.wait(request, lambda: (lambda w: w if w and w["state"] == "ready" else None)(self.cli("show", "--request", request)["workspace"]))
            self.wait(request, (Path(ws["path"]) / "result-handed-off").exists)
            submitted, = self.items("cards", request)
            assert submitted["state"] == "review" and self.cli("result", "--request", request)["result"] is None
            process.kill()  # Adapter is paused between the durable submission and its ACP response.
            process.wait(timeout=5)
        with self.daemon():
            assert self.verify(request, "orchard") == submitted["revision"]
            self.owner_questions()


if __name__ == "__main__":
    with tempfile.TemporaryDirectory(prefix="artel-acp-e2e-") as directory:
        os.umask(0o077)
        Acceptance(Path(directory).resolve()).run()
    print("ACP CLI acceptance passed (review return, interrupted handoff, addressed owner decision)")
