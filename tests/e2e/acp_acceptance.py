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
        self.invocation_log = root / "adapter-invocations.jsonl"
        self.owner_dirty_readme = "base\nowner-dirty-edit\n"
        self.owner_untracked = "owner-scratch\n"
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
        command = [sys.executable, "-B", str(AGENT), "acceptance", str(self.invocation_log)]
        profiles = {role: {"command": command, "home": str(self.root / role), "model": model}
                    for role, model in (("coordinator", "gpt-6.2-astra"), ("developer", "gemini-pro-orchestrator-neon"))}
        profiles["coordinator"]["level"] = {"id": "reasoning_effort", "value": "high"}
        self.config.write_text(json.dumps({"artelctl": str(BIN / "artelctl"), "projects": {self.project: profiles}}))
        self.config.chmod(0o600)

    def cli(self, command, *args):
        # A fresh process exits after every call, including request creation.
        return json.loads(subprocess.check_output([BIN / "artelctl", "requests", command, "--endpoint", self.endpoint,
                                                   "--token-file", self.token, *args], env=self.env, timeout=5))

    def stats(self, command, *args):
        return json.loads(subprocess.check_output([BIN / "artelctl", "stats", command, "--endpoint", self.endpoint,
                                                   "--token-file", self.token, *args], env=self.env, timeout=5))

    def ready_workspace(self, request):
        ws = self.cli("show", "--request", request)["workspace"]
        return ws if ws and ws["state"] == "ready" else None

    def invocations(self, request):
        if not self.invocation_log.exists():
            return []
        entries = [json.loads(line) for line in self.invocation_log.read_text(encoding="utf-8").splitlines() if line]
        return [entry for entry in entries if entry["request_id"] == request]

    def wait_idle(self, request):
        self.wait(request, lambda: self.stats("request", "--request", request)["live"]["running"] == [])

    def assert_owner_checkout_dirty(self):
        assert self.git("rev-parse", "HEAD").strip() == self.base_head
        assert self.git("symbolic-ref", "--short", "HEAD").strip() == self.base_branch
        assert self.git("status", "--porcelain") == " M README.txt\n?? owner-untracked.txt\n"
        assert (self.repo / "README.txt").read_text(encoding="utf-8") == self.owner_dirty_readme
        assert (self.repo / "owner-untracked.txt").read_text(encoding="utf-8") == self.owner_untracked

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
            ("review", "development", "coordinator"), ("development", "review", developer),
            ("review", "done", "coordinator")]
        assert history[2]["revision"] == "" and history[2]["reason"] == "Review: add a final newline."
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

    def start_worktree_interleaving(self):
        (self.repo / "README.txt").write_text(self.owner_dirty_readme, encoding="utf-8")
        (self.repo / "owner-untracked.txt").write_text(self.owner_untracked, encoding="utf-8")
        self.assert_owner_checkout_dirty()

        req_a = self.submit("Worktree A: edit README and wait for owner choice")
        dec_a, = self.wait(req_a, lambda: self.items("decisions", req_a))
        assert dec_a["choice"] == "" and dec_a["question"] == "Which suffix for request A?"
        assert dec_a["options"] == ["alpha", "beta"] and dec_a["recommendation"] == "alpha"
        card_a, = self.items("cards", req_a)
        assert card_a["state"] == "development"
        ws_a = self.wait(req_a, lambda: self.ready_workspace(req_a))
        assert ws_a["base_revision"] == self.base_head
        assert ws_a["branch"] == f"artel/request/{req_a}"
        assert Path(ws_a["path"]).is_dir()
        self.wait(req_a, lambda: (Path(ws_a["path"]) / "README.txt").read_text(encoding="utf-8") == "base\nrequest-a-draft\n")
        self.wait_idle(req_a)

        req_b = self.submit("Worktree B: edit README while A waits")
        res_b = self.wait(req_b, lambda: self.cli("result", "--request", req_b)["result"])
        self.wait_idle(req_b)
        outcome_b = self.cli("result", "--request", req_b)
        shown_b = self.cli("show", "--request", req_b)
        ws_b = outcome_b["workspace"]
        assert shown_b["state"] == "done" and shown_b["workspace"] == ws_b
        assert ws_b is not None and ws_b["base_revision"] == self.base_head
        assert ws_b["branch"] == f"artel/request/{req_b}"
        assert ws_b["state"] == "ready" and Path(ws_b["path"]).is_dir() and ws_b["path"] != ws_a["path"]
        rev_b = res_b["revision"]
        assert self.git("rev-parse", ws_b["branch"]).strip() == rev_b
        assert self.git("rev-list", "--count", f"{ws_b['base_revision']}..{rev_b}").strip() == "1"
        assert self.git("diff", "--name-only", f"{ws_b['base_revision']}..{rev_b}").splitlines() == ["README.txt"]
        assert self.git("show", f"{rev_b}:README.txt") == "base\nrequest-b:bravo\n"
        assert (Path(ws_b["path"]) / "README.txt").read_text(encoding="utf-8") == "base\nrequest-b:bravo\n"
        assert not (Path(ws_b["path"]) / "owner-untracked.txt").exists()

        shown_a = self.cli("show", "--request", req_a)
        assert shown_a["state"] == "in_progress" and shown_a["workspace"] == ws_a
        assert self.items("decisions", req_a) == [dec_a]
        assert (Path(ws_a["path"]) / "README.txt").read_text(encoding="utf-8") == "base\nrequest-a-draft\n"
        assert self.git("rev-parse", ws_a["branch"]).strip() == self.base_head
        assert self.turns(req_a) == ["coordinator", card_a["id"], "coordinator"]
        self.assert_owner_checkout_dirty()
        return {"req_a": req_a, "dec_a": dec_a, "card_a": card_a, "ws_a": ws_a,
                "req_b": req_b, "ws_b": ws_b, "rev_b": rev_b}

    def finish_worktree_interleaving_and_trigger_loss(self, state):
        req_a, dec_a, ws_a = state["req_a"], state["dec_a"], state["ws_a"]
        req_b, ws_b, rev_b = state["req_b"], state["ws_b"], state["rev_b"]

        self.assert_owner_checkout_dirty()
        assert (Path(ws_a["path"]) / "README.txt").read_text(encoding="utf-8") == "base\nrequest-a-draft\n"
        outcome_b = self.cli("result", "--request", req_b)
        assert outcome_b["result"]["revision"] == rev_b and outcome_b["workspace"] == ws_b

        self.cli("answer", "--request", req_a, "--decision", dec_a["id"], "--choice", "beta")
        res_a = self.wait(req_a, lambda: self.cli("result", "--request", req_a)["result"])
        self.wait_idle(req_a)
        outcome_a = self.cli("result", "--request", req_a)
        shown_a = self.cli("show", "--request", req_a)
        rev_a = res_a["revision"]
        assert rev_a != rev_b
        assert shown_a["state"] == "done" and shown_a["workspace"] == outcome_a["workspace"] == ws_a
        assert self.git("rev-parse", ws_a["branch"]).strip() == rev_a
        assert self.git("rev-list", "--count", f"{ws_a['base_revision']}..{rev_a}").strip() == "1"
        assert self.git("diff", "--name-only", f"{ws_a['base_revision']}..{rev_a}").splitlines() == ["README.txt"]
        assert self.git("show", f"{rev_a}:README.txt") == "base\nrequest-a-draft\nrequest-a-choice:beta\n"
        assert self.git("merge-base", rev_a, rev_b).strip() == self.base_head
        assert self.git("rev-parse", ws_b["branch"]).strip() == rev_b
        assert self.git("show", f"{rev_b}:README.txt") == "base\nrequest-b:bravo\n"
        assert Path(ws_a["path"]).is_dir() and Path(ws_b["path"]).is_dir()
        self.assert_owner_checkout_dirty()

        coord_proj = self.stats("agents", "--project", self.project, "--role", "coordinator")
        dev_proj = self.stats("agents", "--project", self.project, "--role", "developer")
        assert len(coord_proj["groups"]) == 1 and len(dev_proj["groups"]) == 1
        coord_pk = coord_proj["groups"][0]["key"]["profile_key"]
        dev_pk = dev_proj["groups"][0]["key"]["profile_key"]
        assert coord_pk and dev_pk and coord_pk != dev_pk
        for req in (req_a, req_b):
            req_agents = self.stats("agents", "--request", req)
            assert len(req_agents["groups"]) == 2
            by_role = {g["key"]["role"]: g["key"]["profile_key"] for g in req_agents["groups"]}
            assert by_role == {"coordinator": coord_pk, "developer": dev_pk}
        state["rev_a"] = rev_a
        state["coord_pk"] = coord_pk
        state["dev_pk"] = dev_pk

        req_c = self.submit("Worktree C: draft edit before workspace loss")
        dec_c, = self.wait(req_c, lambda: self.items("decisions", req_c))
        assert dec_c["choice"] == ""
        card_c, = self.items("cards", req_c)
        assert card_c["state"] == "development"
        ws_c = self.wait(req_c, lambda: self.ready_workspace(req_c))
        self.wait(req_c, lambda: (Path(ws_c["path"]) / "README.txt").read_text(encoding="utf-8") == "base\nrequest-c-draft\n")
        self.wait_idle(req_c)
        inv_c = self.invocations(req_c)
        assert [e["event"] for e in inv_c].count("spawn") == 3 and [e["event"] for e in inv_c].count("prompt") == 3
        assert all(e["cwd"] == ws_c["path"] for e in inv_c)

        aside = self.root / f"moved-aside-{req_c}"
        Path(ws_c["path"]).rename(aside)
        assert not Path(ws_c["path"]).exists()
        assert (aside / "README.txt").read_text(encoding="utf-8") == "base\nrequest-c-draft\n"

        self.cli("answer", "--request", req_c, "--decision", dec_c["id"], "--choice", "alpha")
        notices = self.wait(req_c, lambda: [
            m for m in self.items("channel", req_c)
            if m["author"] == "arteld" and m["recipient"] == "owner"
        ])
        assert len(notices) == 1
        notice = notices[0]
        assert "request worktree is missing" in notice["text"]
        token_secret = self.token.read_text().strip()
        for sensitive in (str(self.root), str(self.repo), ws_c["path"], str(aside), str(self.root / "db"), token_secret):
            assert sensitive not in notice["text"], f"leaked {sensitive} in {notice['text']}"
        assert not Path(ws_c["path"]).exists()
        assert (aside / "README.txt").read_text(encoding="utf-8") == "base\nrequest-c-draft\n"
        assert self.cli("show", "--request", req_c)["workspace"] == ws_c
        assert self.invocations(req_c) == inv_c

        stats_c = self.stats("request", "--request", req_c)
        assert stats_c["live"]["running"] == [] and stats_c["live"]["queued"] == []
        assert len(stats_c["live"]["blocked"]) == 1
        blocked = stats_c["live"]["blocked"][0]
        assert blocked["participant"] == "coordinator"
        assert blocked["blocker"]["kind"] == "setup_failure"
        assert blocked["blocker"]["failure_kind"] == "preflight"
        assert blocked["blocker"]["turn_phase"] == "setup"
        assert stats_c["reliability"]["failed_starts"] == 1
        assert stats_c["reliability"]["blocked_turns"] == 1
        assert stats_c["reliability"]["by_failure_kind"] == {"preflight": 1}

        return {"req_c": req_c, "ws_c": ws_c, "aside": aside, "invocations": inv_c,
                "stats_c": stats_c, "notices": notices}

    def verify_after_loss_restart(self, state, loss):
        req_d = self.submit("Worktree D: peer completes while C stays blocked")
        res_d = self.wait(req_d, lambda: self.cli("result", "--request", req_d)["result"])
        self.wait_idle(req_d)
        ws_d = self.ready_workspace(req_d)
        rev_d = res_d["revision"]
        assert ws_d is not None and self.git("show", f"{rev_d}:README.txt") == "base\nrequest-d:delta\n"

        req_c, ws_c, aside = loss["req_c"], loss["ws_c"], loss["aside"]
        assert not Path(ws_c["path"]).exists()
        assert (aside / "README.txt").read_text(encoding="utf-8") == "base\nrequest-c-draft\n"
        assert self.invocations(req_c) == loss["invocations"]
        notices_after = [m for m in self.items("channel", req_c) if m["author"] == "arteld" and m["recipient"] == "owner"]
        assert notices_after == loss["notices"]
        stats_c_after = self.stats("request", "--request", req_c)
        assert stats_c_after["live"]["running"] == [] and stats_c_after["live"]["queued"] == []
        assert len(stats_c_after["live"]["blocked"]) == 1
        assert stats_c_after["reliability"]["total_turns"] == loss["stats_c"]["reliability"]["total_turns"]
        assert stats_c_after["reliability"]["failed_starts"] == 1
        assert stats_c_after["reliability"]["blocked_turns"] == 1

        for req, ws, rev, expected_readme in (
            (state["req_a"], state["ws_a"], state["rev_a"], "base\nrequest-a-draft\nrequest-a-choice:beta\n"),
            (state["req_b"], state["ws_b"], state["rev_b"], "base\nrequest-b:bravo\n"),
        ):
            shown = self.cli("show", "--request", req)
            outcome = self.cli("result", "--request", req)
            assert shown["state"] == "done" and shown["workspace"] == outcome["workspace"] == ws
            assert outcome["result"]["revision"] == rev
            assert Path(ws["path"]).is_dir()
            assert self.git("rev-parse", ws["branch"]).strip() == rev
            assert self.git("show", f"{rev}:README.txt") == expected_readme

        self.assert_owner_checkout_dirty()
        coord_proj = self.stats("agents", "--project", self.project, "--role", "coordinator")
        dev_proj = self.stats("agents", "--project", self.project, "--role", "developer")
        assert len(coord_proj["groups"]) == 1 and coord_proj["groups"][0]["key"]["profile_key"] == state["coord_pk"]
        assert len(dev_proj["groups"]) == 1 and dev_proj["groups"][0]["key"]["profile_key"] == state["dev_pk"]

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
            state = self.start_worktree_interleaving()
        with self.daemon():
            loss = self.finish_worktree_interleaving_and_trigger_loss(state)
        with self.daemon():
            self.verify_after_loss_restart(state, loss)


if __name__ == "__main__":
    with tempfile.TemporaryDirectory(prefix="artel-acp-e2e-") as directory:
        os.umask(0o077)
        Acceptance(Path(directory).resolve()).run()
    print("ACP CLI acceptance passed (review return, interrupted handoff, addressed owner decision, isolated request worktrees, restart and workspace loss)")
