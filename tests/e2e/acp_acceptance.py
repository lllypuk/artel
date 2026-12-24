"""Submit work through the owner CLI to a real daemon and deterministic ACP adapters."""
from contextlib import contextmanager
from datetime import datetime
import json
import os
from pathlib import Path
import re
import select
import shutil
import socket
import sqlite3
import subprocess
import sys
import tempfile
import threading
import time
import uuid

from verified_tls import VerifiedHTTPSConnection, daemon_record, fixture_tls

ROOT = Path(__file__).resolve().parents[2]
BIN = Path(os.environ["ARTEL_TEST_BIN_DIR"])
AGENT = ROOT / "internal/acp/testdata/agent.py"


class Acceptance:
    def __init__(self, root):
        self.root = root
        self.repo = root / "repo"
        self.review_repo = root / "review-repo"
        self.token = root / "private/owner.token"
        self.config = root / "private/acp.json"
        self.invocation_log = root / "adapter-invocations.jsonl"
        self.revmux_log = root / "revmux-invocations.jsonl"
        self.revmux_exec_log = root / "revmux-exec-marker.jsonl"
        self.parallel_sync = root / "parallel-sync"
        self.parallel_timeline = self.parallel_sync / "timeline.jsonl"
        self.owner_dirty_readme = "base\nowner-dirty-edit\n"
        self.owner_untracked = "owner-scratch\n"
        for name in ("repo", "review-repo", "private", "owner-home", "coordinator", "developer",
                     "tmp", "bin", "revmux-config", "revmux-home", "parallel-sync"):
            (root / name).mkdir(mode=0o700)
        self.env = {"PATH": "/usr/bin:/bin", "HOME": str(root / "owner-home"),
                    "TMPDIR": str(root / "tmp"), "GIT_CONFIG_NOSYSTEM": "1"}
        self.git("init", "-q")
        (self.repo / "README.txt").write_text("base\n", encoding="utf-8")
        self.git("add", "README.txt")
        self.git("-c", "user.name=Owner", "-c", "user.email=owner@example.invalid", "commit", "-qm", "base")
        self.base_head = self.git("rev-parse", "HEAD").strip()
        self.base_branch = self.git("symbolic-ref", "--short", "HEAD").strip()

        self.git_in(self.review_repo, "init", "-q")
        (self.review_repo / "README.txt").write_text("base\n", encoding="utf-8")
        self.git_in(self.review_repo, "add", "README.txt")
        self.git_in(self.review_repo, "-c", "user.name=Owner", "-c", "user.email=owner@example.invalid",
                    "commit", "-qm", "base")
        self.review_base_head = self.git_in(self.review_repo, "rev-parse", "HEAD").strip()

    def git_in(self, repo, *args):
        return subprocess.check_output(["git", *args], cwd=repo, env=self.env, text=True, timeout=5)

    def git(self, *args):
        return self.git_in(self.repo, *args)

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
                self.endpoint = "https://" + match[1]
                yield process
            finally:
                if process.poll() is None:
                    process.terminate()
                    try:
                        process.wait(timeout=10)
                    except subprocess.TimeoutExpired:
                        process.kill()
                        raise

    def owner_http(self, method, path, body):
        conn = VerifiedHTTPSConnection(self.endpoint.removeprefix("https://"), timeout=5)
        try:
            conn.request(method, path, json.dumps(body),
                         {"Authorization": "Bearer " + self.token.read_text().strip(),
                          "Idempotency-Key": str(uuid.uuid4()), "Content-Type": "application/json"})
            response = conn.getresponse()
            raw = response.read().decode("utf-8")
            return response.status, json.loads(raw)
        finally:
            conn.close()

    def write_fake_revmux(self):
        script_path = self.root / "bin/fake-revmux"
        script = f"""#!{sys.executable}
import json, os, re, subprocess, sys, time
from pathlib import Path

with open({repr(str(self.revmux_exec_log))}, "a", encoding="utf-8") as execf:
    execf.write(json.dumps({{"argv": sys.argv[1:]}}) + "\\n")

argv = sys.argv[1:]
def flag_val(prefix):
    for a in argv:
        if a.startswith(prefix):
            return a[len(prefix):]
    return ""

assert "--force" not in argv and "--markdown" not in argv, argv
task = flag_val("--task=")
run_name = flag_val("--run=")
tasks_dir = flag_val("--tasks-dir=")
workdir = flag_val("--workdir=")
profile = flag_val("--profile=")

if argv[-1] == "config":
    assert "--agy-bin=agy" in argv, argv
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

assert "--no-tui" in argv and "--codex-sandbox=read-only" in argv, argv
input_dir = Path(tasks_dir) / task / run_name / "input"
scope = (input_dir / "scope.md").read_text(encoding="utf-8")
goal = (input_dir / "goal.md").read_text(encoding="utf-8")
base_m = re.search(r"- Base: `([0-9a-f]+)`", scope)
head_m = re.search(r"- Head: `([0-9a-f]+)`", scope)
assert base_m and head_m, scope
base_sha, head_sha = base_m.group(1), head_m.group(1)

with open({repr(str(self.revmux_log))}, "a", encoding="utf-8") as logf:
    logf.write(json.dumps({{
        "task": task, "run": run_name, "profile": profile,
        "base": base_sha, "head": head_sha, "goal": goal, "scope": scope,
    }}) + "\\n")

if "Review clean 3-card:" in goal:
    assert profile == "hybrid" and run_name == "01-initial", (profile, run_name)
    for expected_file in ("card1.txt", "card2.txt", "card3.txt", "integration.txt"):
        assert expected_file in scope, scope
    print(json.dumps({{
        "scope": {{"task": task, "run": run_name}},
        "sources": {{"expected": 2, "reported": 2, "degraded": [], "agents": [{{"name": "reviewer", "degraded": False}}, {{"name": "peer", "degraded": False}}]}},
        "findings": [{{
            "id": "minor-1", "file": "integration.txt", "line": 1, "end_line": 1,
            "severity": "minor", "confidence": 75, "title": "Style note",
            "body": "Optional formatting", "fix": "Keep as is",
            "verdict": "confirmed", "reason": "non-gating",
            "sources": ["reviewer"], "lenses": ["quality"]
        }}],
        "open_questions": [],
        "gate_passed": True,
        "gating_count": 0,
    }}))
    sys.exit(1)

if "Review rework major:" in goal:
    if run_name == "01-initial":
        assert profile == "hybrid", profile
        print(json.dumps({{
            "scope": {{"task": task, "run": run_name}},
            "sources": {{"expected": 2, "reported": 2, "degraded": [], "agents": [{{"name": "reviewer", "degraded": False}}, {{"name": "peer", "degraded": False}}]}},
            "findings": [{{
                "id": "major-1", "file": "a.txt", "line": 1, "end_line": 1,
                "severity": "major", "confidence": 95, "title": "Buggy a.txt",
                "body": "Contains v1-buggy", "fix": "Write v2-fixed",
                "verdict": "confirmed", "reason": "verified",
                "sources": ["reviewer"], "lenses": ["bugs"]
            }}],
            "open_questions": [],
            "gate_passed": False,
            "gating_count": 1,
        }}))
        sys.exit(1)
    assert profile == "hybrid-final" and run_name == "02-after-fix", (profile, run_name)
    fixed_content = subprocess.check_output(["git", "-C", workdir, "show", f"{{head_sha}}:a.txt"], text=True)
    assert fixed_content == "v2-fixed\\n", repr(fixed_content)
    print(json.dumps({{
        "scope": {{"task": task, "run": run_name}},
        "sources": {{"expected": 2, "reported": 2, "degraded": [], "agents": [{{"name": "reviewer", "degraded": False}}, {{"name": "peer", "degraded": False}}]}},
        "findings": [],
        "open_questions": [],
        "gate_passed": True,
        "gating_count": 0,
    }}))
    sys.exit(0)

if "Review degraded retry:" in goal:
    assert profile == "hybrid", profile
    if run_name == "01-initial":
        print(json.dumps({{
            "scope": {{"task": task, "run": run_name}},
            "sources": {{"expected": 2, "reported": 1, "degraded": ["peer"], "agents": [{{"name": "reviewer", "degraded": False}}, {{"name": "peer", "degraded": True}}]}},
            "findings": [],
            "open_questions": [],
            "gate_passed": False,
            "gating_count": 0,
        }}))
        sys.exit(0)
    assert run_name == "02-retry", run_name
    print(json.dumps({{
        "scope": {{"task": task, "run": run_name}},
        "sources": {{"expected": 2, "reported": 2, "degraded": [], "agents": [{{"name": "reviewer", "degraded": False}}, {{"name": "peer", "degraded": False}}]}},
        "findings": [],
        "open_questions": [],
        "gate_passed": True,
        "gating_count": 0,
    }}))
    sys.exit(0)

if "ParallelSeq " in goal:
    req_id = task.removeprefix("artel-")
    run_id = f"revmux-{{task}}-{{run_name}}-{{os.getpid()}}"
    with open({repr(str(self.parallel_timeline))}, "a", encoding="utf-8") as tl:
        tl.write(json.dumps({{"event": "revmux_start", "turn_id": run_id, "request_id": req_id, "role": "revmux", "tag": "revmux", "ts": time.time()}}) + "\\n")
    time.sleep(0.15)
    with open({repr(str(self.parallel_timeline))}, "a", encoding="utf-8") as tl:
        tl.write(json.dumps({{"event": "revmux_end", "turn_id": run_id, "request_id": req_id, "role": "revmux", "tag": "revmux", "ts": time.time()}}) + "\\n")
    print(json.dumps({{
        "scope": {{"task": task, "run": run_name}},
        "sources": {{"expected": 2, "reported": 2, "degraded": [], "agents": [{{"name": "reviewer", "degraded": False}}, {{"name": "peer", "degraded": False}}]}},
        "findings": [],
        "open_questions": [],
        "gate_passed": True,
        "gating_count": 0,
    }}))
    sys.exit(0)

raise AssertionError(f"unexpected review goal: {{goal}}")
"""
        script_path.write_text(script, encoding="utf-8")
        script_path.chmod(0o700)
        return script_path

    def bootstrap(self):
        fake_revmux = self.write_fake_revmux()
        with self.daemon(configured=False):
            reg1 = self.projects_cli("register", "--name", "ACP fixture", "--root", str(self.repo))
            assert reg1["review_mode"] == "coordinator" and reg1["root_path"] == str(self.repo) and reg1["version"] == 1, reg1

            reg2 = self.projects_cli("register", "--name", "ACP revmux fixture", "--root", str(self.review_repo),
                                     "--review-mode", "revmux")
            assert reg2["review_mode"] == "revmux" and reg2["root_path"] == str(self.review_repo) and reg2["version"] == 1, reg2

            found1, = self.projects_cli("list", "--root", str(self.repo))["items"]
            found2, = self.projects_cli("list", "--root", str(self.review_repo))["items"]
            assert found1["id"] == reg1["id"] and found1["review_mode"] == "coordinator", found1
            assert found2["id"] == reg2["id"] and found2["review_mode"] == "revmux", found2
            self.project = found1["id"]
            self.review_project = found2["id"]

            listed = self.projects_cli("list")["items"]
            modes = {p["id"]: p["review_mode"] for p in listed}
            assert modes == {self.project: "coordinator", self.review_project: "revmux"}, modes

            self.assert_readiness_before_config(self.project, "ACP fixture", self.repo, self.base_head, "coordinator")
            self.assert_readiness_before_config(self.review_project, "ACP revmux fixture", self.review_repo,
                                                self.review_base_head, "revmux")
            self.assert_no_execution_before_first_request()

        command = [sys.executable, "-B", str(AGENT), "acceptance", str(self.invocation_log)]
        profiles = {role: {"command": command, "home": str(self.root / role), "model": model}
                    for role, model in (("coordinator", "gpt-6.2-astra"), ("developer", "gemini-pro-orchestrator-neon"))}
        profiles["coordinator"]["level"] = {"id": "reasoning_effort", "value": "high"}
        review_profiles = dict(profiles)
        review_profiles["review"] = {
            "binary": str(fake_revmux),
            "config_dir": str(self.root / "revmux-config"),
            "home": str(self.root / "revmux-home"),
            "path_dirs": [str(Path(sys.executable).parent)],
            "timeout_seconds": 30,
            "initial_profile": "hybrid",
            "confirm_profile": "hybrid-final",
            "max_rounds": 3,
        }
        self.config.write_text(json.dumps({
            "artelctl": str(BIN / "artelctl"),
            "projects": {self.project: profiles, self.review_project: review_profiles},
        }))
        self.config.chmod(0o600)

    def projects_cli_raw(self, cred_flag, cred_path, command, *args):
        return subprocess.run(
            [BIN / "artelctl", "projects", command, "--endpoint", self.endpoint, cred_flag, str(cred_path), *args],
            env=self.env, text=True, capture_output=True, timeout=30, check=False,
        )

    def projects_cli(self, command, *args, expected_code=0):
        res = self.projects_cli_raw("--token-file", self.token, command, *args)
        assert res.returncode == expected_code, (command, args, res.returncode, res.stdout, res.stderr)
        assert res.stderr == "", (command, args, res.stderr)
        return json.loads(res.stdout)

    def assert_no_execution_before_first_request(self):
        assert not self.invocation_log.exists(), "readiness must not launch ACP adapters"
        assert not self.revmux_exec_log.exists(), "readiness must not launch revmux"
        assert not self.revmux_log.exists(), "readiness must not record revmux rounds"
        assert not (self.root / "db.worktrees").exists(), "readiness must not create git worktrees"

    def _assert_readiness_common(self, report, project_id, name, root, head, review_mode):
        assert report["project"] == {
            "id": project_id,
            "name": name,
            "root_path": str(root),
            "review_mode": review_mode,
            "archived": False,
            "version": 1,
        }, report["project"]
        assert report["configured"]["review_mode"] == review_mode, report["configured"]
        assert report["configured"]["review_required_for_new_requests"] is (review_mode == "revmux"), report["configured"]
        assert report["checks"]["project"]["status"] == "pass", report["checks"]["project"]
        ws = report["checks"]["workspace"]
        assert ws["status"] == "pass" and ws["git_repository"] is True, ws
        assert ws["head_commit_present"] is True and ws["head_revision"] == head and ws["worktree_constraints_ok"] is True, ws
        unverified_codes = {item["code"] for item in report["unverified"]}
        expected_unverified = {
            "adapter_execution_not_run",
            "adapter_auth_and_model_not_checked",
            "live_session_not_checked",
            "worktree_creation_not_executed",
        }
        if review_mode == "revmux":
            expected_unverified.add("revmux_execution_not_run")
        assert expected_unverified.issubset(unverified_codes), (expected_unverified, unverified_codes)
        boundary = report["delivery_boundary"]
        assert boundary["scope"] == "local_verified_git_revision", boundary
        assert boundary["worktree_branch_prefix"] == "artel/request/", boundary
        assert "local_git_worktree_commits" in boundary["allowed"], boundary
        assert "git_push" in boundary["disallowed"], boundary

    def assert_readiness_before_config(self, project_id, name, root, head, review_mode):
        report = self.projects_cli("readiness", "--project", project_id, expected_code=3)
        assert report["ready"] is False, report
        self._assert_readiness_common(report, project_id, name, root, head, review_mode)
        cfg = report["configured"]
        assert cfg["acp_config_loaded"] is False and cfg["acp_project_configured"] is False, cfg
        assert cfg["coordinator_profile_configured"] is False and cfg["developer_profile_configured"] is False, cfg
        assert cfg["revmux_configured"] is False, cfg
        acp_check = report["checks"]["acp"]
        assert acp_check["status"] == "fail" and acp_check["required"] is True, acp_check
        assert "acp_config_not_loaded" in {i["code"] for i in acp_check["issues"]}, acp_check
        rev_check = report["checks"]["review"]
        assert rev_check["mode"] == review_mode, rev_check
        if review_mode == "coordinator":
            assert rev_check["status"] == "not_required" and rev_check["required"] is False, rev_check
        else:
            assert rev_check["status"] == "fail" and rev_check["required"] is True, rev_check
            assert "acp_config_not_loaded" in {i["code"] for i in rev_check["issues"]}, rev_check

    def assert_readiness_after_config(self, project_id, name, root, head, review_mode):
        res = self.projects_cli_raw("--token-file", self.token, "readiness", "--project", project_id)
        assert res.returncode == 0, (project_id, res.returncode, res.stdout, res.stderr)
        assert res.stderr == "", (project_id, res.stderr)
        token_secret = self.token.read_text().strip()
        for sensitive in (
            token_secret,
            str(self.config),
            str(self.root / "coordinator"),
            str(self.root / "developer"),
            str(self.root / "revmux-config"),
            str(self.root / "revmux-home"),
            "fake-revmux",
            "gpt-6.2-astra",
            "gemini-pro-orchestrator-neon",
            "hybrid",
            "hybrid-final",
        ):
            assert sensitive not in res.stdout, f"leaked {sensitive} in readiness output"
        report = json.loads(res.stdout)
        assert report["ready"] is True, report
        self._assert_readiness_common(report, project_id, name, root, head, review_mode)
        cfg = report["configured"]
        assert cfg["acp_config_loaded"] is True and cfg["acp_project_configured"] is True, cfg
        assert cfg["coordinator_profile_configured"] is True and cfg["developer_profile_configured"] is True, cfg
        acp_check = report["checks"]["acp"]
        assert acp_check["status"] == "pass" and acp_check["artelctl"]["status"] == "pass", acp_check
        assert acp_check["coordinator"]["status"] == "pass" and acp_check["coordinator"]["executable_ok"] is True and acp_check["coordinator"]["home_ok"] is True, acp_check
        assert acp_check["developer"]["status"] == "pass" and acp_check["developer"]["executable_ok"] is True and acp_check["developer"]["home_ok"] is True, acp_check
        rev_check = report["checks"]["review"]
        assert rev_check["mode"] == review_mode, rev_check
        if review_mode == "coordinator":
            assert cfg["revmux_configured"] is False, cfg
            assert rev_check["status"] == "not_required" and rev_check["required"] is False, rev_check
        else:
            assert cfg["revmux_configured"] is True and cfg["revmux_max_rounds"] == 3 and cfg["revmux_timeout_seconds"] == 30, cfg
            assert rev_check["status"] == "pass" and rev_check["required"] is True, rev_check
            assert rev_check["binary_ok"] is True and rev_check["config_dir_ok"] is True and rev_check["home_ok"] is True, rev_check
            assert rev_check["path_dirs_ok"] is True and rev_check["reviews_root_ok"] is True, rev_check

    def verify_post_restart_projects_readiness(self):
        found1, = self.projects_cli("list", "--root", str(self.repo))["items"]
        found2, = self.projects_cli("list", "--root", str(self.review_repo))["items"]
        assert found1["id"] == self.project and found2["id"] == self.review_project, (found1, found2)
        self.assert_readiness_after_config(self.project, "ACP fixture", self.repo, self.base_head, "coordinator")
        self.assert_readiness_after_config(self.review_project, "ACP revmux fixture", self.review_repo,
                                           self.review_base_head, "revmux")
        self.assert_no_execution_before_first_request()

    def cli(self, command, *args):
        # A fresh process exits after every call, including request creation.
        return json.loads(subprocess.check_output([BIN / "artelctl", "requests", command, "--endpoint", self.endpoint,
                                                   "--token-file", self.token, *args], env=self.env, timeout=15))

    def cli_raw(self, cred_flag, cred_path, command, *args):
        return subprocess.run(
            [BIN / "artelctl", "requests", command, "--endpoint", self.endpoint, cred_flag, str(cred_path), *args],
            env=self.env, text=True, capture_output=True, timeout=15, check=False,
        )

    def revmux_calls(self, request):
        if not self.revmux_log.exists():
            return []
        entries = [json.loads(line) for line in self.revmux_log.read_text(encoding="utf-8").splitlines() if line]
        return [entry for entry in entries if entry["task"].startswith(f"artel-{request}")]

    def stats(self, command, *args):
        return json.loads(subprocess.check_output([BIN / "artelctl", "stats", command, "--endpoint", self.endpoint,
                                                   "--token-file", self.token, *args], env=self.env, timeout=5))

    def notif_cli(self, command, *args):
        return json.loads(subprocess.check_output([BIN / "artelctl", "notifications", command, "--endpoint", self.endpoint,
                                                   "--token-file", self.token, *args], env=self.env, timeout=15))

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

    def wait(self, request, read, timeout=20):
        deadline = time.monotonic() + timeout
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

    def verify_coordinator_autonomy(self):
        # 1) Substantive new public-behavior choice: coordinator asks owner with options and recommendation,
        #    and waits without treating silence as consent or blocking another ready request.
        choice_req = self.submit("Autonomy choice and reuse: add public output mode for core and CLI cards")
        dec, = self.wait(choice_req, lambda: self.items("decisions", choice_req))
        assert dec["request_id"] == choice_req and dec["choice"] == ""
        assert dec["author"] == "coordinator" and dec["recipient"] == "owner"
        assert dec["question"] == "Which public CLI output verbosity should this feature use?"
        assert dec["scope"] == "Public output mode for core and CLI cards in this request"
        assert dec["options"] == ["compact", "detailed"] and dec["recommendation"] == "compact"
        self.wait_idle(choice_req)

        # 2) While choice_req waits, an unambiguous single-card request with already-agreed CLI behavior
        #    runs directly without an artificial developer clarification or extra turn.
        direct_req = self.submit(
            "Autonomy direct CLI: preserve agreed projects readiness exit codes (3 ready=false, 0 ready=true) and mandatory close summary"
        )
        direct_res = self.wait(direct_req, lambda: self.cli("result", "--request", direct_req)["result"])
        self.wait_idle(direct_req)
        direct_card, = self.items("cards", direct_req)
        assert direct_card["state"] == "done" and direct_card.get("consultation") is None, direct_card
        assert self.items("decisions", direct_req) == []
        assert self.turns(direct_req) == ["coordinator", direct_card["id"], "coordinator"]
        direct_msgs = self.items("channel", direct_req)
        assert len(direct_msgs) == 1
        assert direct_msgs[0]["author"] == "coordinator" and direct_msgs[0]["recipient"] == direct_card["id"]
        assert "projects readiness exit 3" in direct_msgs[0]["text"] and "mandatory close summary" in direct_msgs[0]["text"]
        direct_hist = self.items("transitions", direct_req, "--card", direct_card["id"])
        assert [(t["from"], t["to"], t["author"]) for t in direct_hist] == [
            ("planned", "development", direct_card["id"]),
            ("development", "review", direct_card["id"]),
            ("review", "done", "coordinator"),
        ]
        direct_rev = direct_res["revision"]
        assert self.git("show", f"{direct_rev}:autonomy-direct.txt") == (
            "readiness_exit_unready=3\nreadiness_exit_ready=0\nclose_summary=required\n"
        )
        direct_stats = self.stats("request", "--request", direct_req)
        assert direct_stats["autonomy"]["owner_decisions_asked"] == 0
        assert direct_stats["autonomy"]["owner_messages"] == 0
        assert direct_stats["autonomy"]["completed_without_recorded_owner_help"] is True
        assert direct_stats["autonomy"]["decision_free"] is True

        # choice_req remained waiting unanswered while direct_req finished.
        assert self.turns(choice_req) == ["coordinator"]
        assert self.items("cards", choice_req) == []
        assert self.items("decisions", choice_req) == [dec]

        # 3) Owner selects the non-recommended option; coordinator splits into 2 dependent cards,
        #    applies the owner's decision to Card 1, and reuses the same answered decision on Card 2
        #    without a second ask, recording rationale in the channel and completing without extra turns.
        self.cli("answer", "--request", choice_req, "--decision", dec["id"], "--choice", "detailed")
        choice_res = self.wait(choice_req, lambda: self.cli("result", "--request", choice_req)["result"])
        self.wait_idle(choice_req)
        choice_decs = self.items("decisions", choice_req)
        assert len(choice_decs) == 1 and choice_decs[0]["choice"] == "detailed" and choice_decs[0]["answered_by"] == "owner"
        c1, c2 = self.items("cards", choice_req)
        assert c1["state"] == "done" and c2["state"] == "done" and c2["depends_on"] == [c1["id"]]
        assert self.turns(choice_req) == ["coordinator", "coordinator", c1["id"], "coordinator", c2["id"], "coordinator"]
        choice_msgs = self.items("channel", choice_req)
        assert len(choice_msgs) == 2
        chosen = choice_decs[0]["choice"]
        assert choice_msgs[0]["author"] == "coordinator" and choice_msgs[0]["recipient"] == c1["id"]
        assert dec["id"] in choice_msgs[0]["text"] and chosen in choice_msgs[0]["text"] and dec["scope"] in choice_msgs[0]["text"]
        assert choice_msgs[1]["author"] == "coordinator" and choice_msgs[1]["recipient"] == c2["id"]
        assert dec["id"] in choice_msgs[1]["text"] and chosen in choice_msgs[1]["text"] and dec["scope"] in choice_msgs[1]["text"]
        choice_rev = choice_res["revision"]
        assert self.git("show", f"{choice_rev}:autonomy-core.txt") == "mode=detailed\n"
        assert self.git("show", f"{choice_rev}:autonomy-cli.txt") == "cli_mode=detailed\n"
        assert len(choice_res["cards"]) == 2
        choice_stats = self.stats("request", "--request", choice_req)
        assert choice_stats["autonomy"]["owner_decisions_asked"] == 1
        assert choice_stats["autonomy"]["owner_decisions_answered"] == 1
        assert choice_stats["autonomy"]["owner_decisions_open_at_end"] == 0
        assert self.git("rev-parse", "HEAD").strip() == self.base_head
        assert self.git("status", "--porcelain") == ""

    def verify_planning_consultation(self):
        # Complex request: coordinator selectively holds a planned card for consultation,
        # developer inspects repo without starting development (core rejects move->development),
        # replies via channel without false block, coordinator revises the card decision and
        # approves implementation via approve-card, then developer implements the revised plan.
        req = self.submit("Planning consult: safe local config persistence with risk check")
        res = self.wait(req, lambda: self.cli("result", "--request", req)["result"])
        self.wait_idle(req)
        card, = self.items("cards", req)
        assert card["state"] == "done", card
        assert card["consultation"] == "resolved", card
        assert card["title"] == "Revised plan: atomic temp-file rename persistence with fsync check", card
        assert self.items("decisions", req) == []
        assert self.turns(req) == ["coordinator", card["id"], "coordinator", card["id"], "coordinator"]
        msgs = self.items("channel", req)
        assert len(msgs) == 2, msgs
        assert msgs[0]["author"] == "coordinator" and msgs[0]["recipient"] == card["id"]
        assert msgs[1]["author"] == card["id"] and msgs[1]["recipient"] == "coordinator"
        assert "atomic temp-file rename" in msgs[1]["text"]
        hist = self.items("transitions", req, "--card", card["id"])
        assert [(t["from"], t["to"], t["author"]) for t in hist] == [
            ("planned", "planned", "coordinator"),
            ("planned", "development", card["id"]),
            ("development", "review", card["id"]),
            ("review", "done", "coordinator"),
        ], hist
        assert "atomic temp-file rename" in hist[0]["reason"], hist[0]
        rev = res["revision"]
        assert self.git("show", f"{rev}:planning-consult.txt") == (
            "strategy=atomic_temp_rename\ncheck=fsync_verified\n"
        )
        stats = self.stats("request", "--request", req)
        assert stats["autonomy"]["owner_decisions_asked"] == 0
        assert stats["autonomy"]["owner_messages"] == 0
        assert stats["autonomy"]["completed_without_recorded_owner_help"] is True
        assert stats["quality"]["rework_returns"] == 0
        assert stats["reliability"]["blocked_turns"] == 0
        assert self.git("rev-parse", "HEAD").strip() == self.base_head
        assert self.git("status", "--porcelain") == ""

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

    def verify_revmux_reviews(self):
        # 1) Three-card request + integration commit passes with one minor-only hybrid run.
        clean_req = self.cli("create", "--project", self.review_project,
                             "--goal", "Review clean 3-card: integrate three cards")["id"]
        assert self.cli("show", "--request", clean_req)["review_required"] is True
        clean_res = self.wait(clean_req, lambda: self.cli("result", "--request", clean_req)["result"], timeout=45)
        self.wait_idle(clean_req)
        assert len(clean_res["cards"]) == 3
        clean_reviews = self.items("reviews", clean_req)
        assert len(clean_reviews) == 1
        cr = clean_reviews[0]
        assert cr["state"] == "passed" and cr["profile"] == "hybrid" and cr["exit_code"] == 1
        assert cr["gate_passed"] is True and cr["gating_count"] == 0
        assert cr["base_revision"] == self.review_base_head and cr["head_revision"] == clean_res["revision"]
        assert cr["sources"] == {"expected": 2, "reported": 2, "degraded": []}
        assert len(cr["findings"]) == 1 and cr["findings"][0]["severity"] == "minor"
        assert self.cli("review", "--request", clean_req, "--review", cr["id"]) == cr
        calls = self.revmux_calls(clean_req)
        assert len(calls) == 1
        assert f"git diff {self.review_base_head}..{clean_res['revision']}" in calls[0]["scope"].splitlines()

        # Verify CLI authorization boundaries against owner and developer credentials.
        dev_cred = self.root / "private/dev-boundary.grant"
        subprocess.check_call([BIN / "artelctl", "requests", "credential", "--endpoint", self.endpoint,
                               "--token-file", self.token, "--request", clean_req,
                               "--participant", clean_res["cards"][0]["card_id"], "--output", dev_cred],
                              env=self.env, timeout=15)
        assert self.cli_raw("--agent-file", dev_cred, "request-review", "--revision", clean_res["revision"], "--verification", "x").returncode == 1
        assert self.cli_raw("--agent-file", dev_cred, "reviews").returncode == 1
        assert self.cli_raw("--agent-file", dev_cred, "review", "--review", cr["id"]).returncode == 1
        assert self.cli_raw("--token-file", self.token, "request-review", "--request", clean_req,
                            "--revision", clean_res["revision"], "--verification", "owner blocked").returncode == 1
        assert self.projects_cli_raw("--token-file", dev_cred, "list").returncode == 1
        assert self.projects_cli_raw("--token-file", dev_cred, "readiness", "--project", self.review_project).returncode == 1
        assert self.projects_cli_raw("--agent-file", dev_cred, "list").returncode == 2
        assert self.projects_cli_raw("--agent-file", dev_cred, "readiness", "--project", self.review_project).returncode == 2

        # 2) Major finding -> owner/coordinator inspect findings -> return done->dev -> fix -> hybrid-final close.
        rework_req = self.cli("create", "--project", self.review_project,
                              "--goal", "Review rework major: fix blocking finding")["id"]
        rework_res = self.wait(rework_req, lambda: self.cli("result", "--request", rework_req)["result"], timeout=45)
        self.wait_idle(rework_req)
        rework_reviews = self.items("reviews", rework_req)
        assert len(rework_reviews) == 2
        r1, r2 = rework_reviews
        assert r1["state"] == "failed" and r1["profile"] == "hybrid" and r1["gating_count"] == 1
        assert r1["base_revision"] == self.review_base_head and r1["head_revision"] != rework_res["revision"]
        assert r1["findings"][0]["severity"] == "major" and r1["findings"][0]["file"] == "a.txt"
        assert r2["state"] == "passed" and r2["profile"] == "hybrid-final" and r2["gating_count"] == 0
        assert r2["base_revision"] == self.review_base_head and r2["head_revision"] == rework_res["revision"]
        assert self.cli("review", "--request", rework_req, "--review", r1["id"]) == r1
        assert self.cli("review", "--request", rework_req, "--review", r2["id"]) == r2
        card_a = next(c for c in self.items("cards", rework_req) if c["title"] == "Card A")
        transitions = self.items("transitions", rework_req, "--card", card_a["id"])
        assert any(tr["from"] == "done" and tr["to"] == "development" and tr["author"] == "coordinator" for tr in transitions), transitions
        assert self.stats("task", "--request", rework_req, "--card", card_a["id"])["quality"]["rework_returns"] == 1
        assert [c["profile"] for c in self.revmux_calls(rework_req)] == ["hybrid", "hybrid-final"]

        # 3) Degraded incomplete report -> owner notice -> explicit retry-of -> pass and close.
        deg_req = self.cli("create", "--project", self.review_project,
                           "--goal", "Review degraded retry: explicit retry after incomplete report")["id"]
        deg_res = self.wait(deg_req, lambda: self.cli("result", "--request", deg_req)["result"], timeout=45)
        self.wait_idle(deg_req)
        deg_reviews = self.items("reviews", deg_req)
        assert len(deg_reviews) == 2
        d1, d2 = deg_reviews
        assert d1["state"] == "degraded" and d1["sources"] == {"expected": 2, "reported": 1, "degraded": ["peer"]}
        assert d2["state"] == "passed" and d2["retry_of"] == d1["id"] and d2["head_revision"] == deg_res["revision"]
        deg_notices = [m for m in self.items("channel", deg_req) if m["author"] == "arteld" and m["recipient"] == "owner"]
        assert len(deg_notices) == 1 and "degraded sources: peer" in deg_notices[0]["text"], deg_notices
        assert str(self.root) not in deg_notices[0]["text"] and self.token.read_text().strip() not in deg_notices[0]["text"]
        assert len(self.revmux_calls(deg_req)) == 2
        assert self.revmux_exec_log.exists() and self.revmux_exec_log.read_text(encoding="utf-8").strip() != ""
        return clean_req, dev_cred

    def verify_manual_grants_after_restart(self, request_id, grant_path):
        old_grant = json.loads(grant_path.read_text())
        previous = old_grant.pop("daemon")
        host, port = self.endpoint.removeprefix("https://").split(":")
        current = daemon_record(host, int(port))
        assert previous["database_instance_id"] == current["database_instance_id"]
        assert previous["certificate_sha256"] != current["certificate_sha256"]
        legacy_path = self.root / "private/legacy-manual.grant"
        legacy_path.write_text(json.dumps(old_grant))
        agent_env = dict(self.env, HOME=str(self.root / "developer"),
                         ARTEL_ENDPOINT="http://example.invalid:7331",
                         ARTEL_TOKEN_FILE=str(self.root / "private/nonexistent.token"))
        for path in (grant_path, legacy_path):
            for address in ([], ["--endpoint", "http://" + host + ":" + port]):
                output = subprocess.check_output(
                    [BIN / "artelctl", "requests", "show", "--agent-file", path, *address],
                    env=agent_env, text=True, timeout=5,
                )
                assert json.loads(output)["id"] == request_id

    def verify_closed_visibility_after_project_upgrade(self, clean_req):
        # Closed coordinator-mode requests keep review_required=false even after switching project to revmux.
        listed_before = self.cli("list", "--project", self.project)["items"]
        closed_coord_id = next(item["id"] for item in listed_before if item["state"] == "done" and item["review_required"] is False)
        status, upgraded = self.owner_http("PATCH", f"/v1/projects/{self.project}", {"review_mode": "revmux", "expected_version": 1})
        assert status == 200 and upgraded["review_mode"] == "revmux"
        assert self.cli("show", "--request", closed_coord_id)["review_required"] is False
        listed_after = {item["id"]: item for item in self.cli("list", "--project", self.project)["items"]}
        assert listed_after[closed_coord_id]["review_required"] is False
        new_after = self.cli("create", "--project", self.project, "--goal", "Visibility check after upgrade")
        assert new_after["review_required"] is True

        # Re-read the 3-card closed request summary in text and default JSON modes after restart without ACP config.
        inv_before = len(self.invocations(clean_req))
        clean_outcome = self.cli("result", "--request", clean_req)
        assert len(clean_outcome["result"]["cards"]) == 3
        assert clean_outcome["result"]["summary"].startswith("Completed Review clean 3-card:")
        clean_text = subprocess.check_output(
            [BIN / "artelctl", "requests", "result", "--endpoint", self.endpoint,
             "--token-file", self.token, "--request", clean_req, "--format", "text"],
            env=self.env, text=True, encoding="utf-8", timeout=15,
        )
        for expected in (
            clean_outcome["result"]["summary"],
            f"Проверенная ревизия: {clean_outcome['result']['revision']}",
            f"Ветка: {clean_outcome['workspace']['branch']}",
            f"Рабочая копия: {clean_outcome['workspace']['path']}",
            "Поставка: локальная ревизия Git, изменения не опубликованы.",
        ):
            assert expected in clean_text, (expected, clean_text)
        assert clean_outcome["result"]["verification"] not in clean_text, clean_text
        for card in clean_outcome["result"]["cards"]:
            assert card["card_id"] not in clean_text, (card["card_id"], clean_text)
        assert len(self.invocations(clean_req)) == inv_before

    def verify_setup_recovery(self):
        rec_repo = self.root / "recovery-repo"
        rec_repo.mkdir(mode=0o700)
        self.git_in(rec_repo, "init", "-q")
        (rec_repo / "README.txt").write_text("base\n", encoding="utf-8")
        self.git_in(rec_repo, "add", "README.txt")
        self.git_in(rec_repo, "-c", "user.name=Owner", "-c", "user.email=owner@example.invalid", "commit", "-qm", "base")
        rec_base = self.git_in(rec_repo, "rev-parse", "HEAD").strip()

        with self.daemon(configured=False):
            rec_proj = self.projects_cli("register", "--name", "Recovery ACP pilot", "--root", str(rec_repo))["id"]

        rec_config = self.root / "private/acp-recovery.json"
        scenario_path = self.root / "recovery-scenario.txt"
        scenario_path.write_text("", encoding="utf-8")
        rec_cmd = [sys.executable, "-B", str(AGENT), "recovery-e2e", str(self.invocation_log), str(scenario_path)]
        profiles = {
            role: {"command": rec_cmd, "home": str(self.root / role), "model": model}
            for role, model in (("coordinator", "gpt-6.2-astra"), ("developer", "gemini-pro-orchestrator-neon"))
        }
        profiles["coordinator"]["level"] = {"id": "reasoning_effort", "value": "high"}
        rec_config.write_text(json.dumps({
            "artelctl": str(BIN / "artelctl"),
            "turn_timeout_seconds": 3,
            "projects": {rec_proj: profiles},
        }), encoding="utf-8")
        rec_config.chmod(0o600)

        saved_config = self.config
        self.config = rec_config
        try:
            def events_for(req_id):
                return self.cli("events", "--request", req_id, "--limit", "100")["events"]

            def work_blocked_events(req_id):
                return [ev for ev in events_for(req_id) if ev["kind"] == "work_blocked"]

            def assert_stale_grant_rejected(grant_path):
                assert grant_path.exists(), f"missing stale grant {grant_path}"
                res = subprocess.run(
                    [BIN / "artelctl", "requests", "show", "--endpoint", self.endpoint, "--agent-file", str(grant_path)],
                    env=self.env, capture_output=True, text=True, timeout=10, check=False,
                )
                assert res.returncode == 1 and "HTTP 401" in res.stderr, (res.returncode, res.stdout, res.stderr)

            def create_recovery_request(slug, goal):
                tmp = scenario_path.with_suffix(".tmp")
                tmp.write_text(slug, encoding="utf-8")
                tmp.replace(scenario_path)
                return self.cli("create", "--project", rec_proj, "--goal", goal)["id"]

            with self.daemon() as proc1:
                # 1) Transient EX_TEMPFAIL=75 on both coordinator and developer -> setup grant rejected 401,
                #    detached child reaped, 1 actual prompt per turn, automatic recovery without restart, zero work_blocked.
                req_ok = create_recovery_request(
                    "transient_both",
                    "Recovery transient both roles: single actual task after setup interruption",
                )
                ok_res = self.wait(req_ok, lambda: self.cli("result", "--request", req_ok)["result"], timeout=30)
                self.wait_idle(req_ok)
                assert "automatic setup recovery" in ok_res["summary"], ok_res
                ok_wt = Path(self.cli("show", "--request", req_ok)["workspace"]["path"])
                for pid in (ok_wt / "fixture-child-pids").read_text(encoding="utf-8").split():
                    assert not Path("/proc", pid).exists(), f"setup child {pid} survived cleanup"
                ok_inv = self.invocations(req_ok)
                assert len([i for i in ok_inv if i["event"] == "prompt"]) == 3, ok_inv
                assert len([i for i in ok_inv if i["event"] == "spawn"]) == 5, ok_inv
                assert work_blocked_events(req_ok) == []
                assert self.items("channel", req_ok) == []
                assert_stale_grant_rejected(ok_wt / "stale-grants/stale-grant-coordinator.json")
                assert_stale_grant_rejected(ok_wt / "stale-grants/stale-grant-developer.json")
                ok_stats = self.stats("request", "--request", req_ok)
                rel = ok_stats["reliability"]
                assert rel["total_turns"] == 5 and rel["setup_only_attempts"] == 2 and rel["prompted_turns"] == 3, rel
                assert rel["automatic_setup_retries"] == 2 and rel["blocked_turns"] == 0, rel
                assert rel["by_recovery_mode"] == {"automatic_setup_retry": 2}, rel
                assert rel["follow_up_after_setup_retry"] == 2, rel
                assert ok_stats["autonomy"]["completed_without_recorded_owner_help"] is True, ok_stats["autonomy"]
                assert ok_stats["waits"]["blocked_ms"] == 0, ok_stats["waits"]

                # 2) Queue fairness + restart safety + exhaustion (EX_TEMPFAIL=75) -> single work_blocked + stale grant rejected.
                req_exhaust = create_recovery_request(
                    "exhaust_restart",
                    "Recovery exhaust with restart: stop after finite retries",
                )
                # Wait for attempt 1 backoff, verify stale grant is already rejected, and verify peer request runs immediately.
                self.wait(req_exhaust, lambda: any(
                    q["queue_reason"] == "setup_retry_backoff" and q["setup_retry_count"] == 1 and q["retry_after"] is not None
                    for q in self.stats("request", "--request", req_exhaust)["live"]["queued"]
                ), timeout=15)
                ex_wt = Path(self.cli("show", "--request", req_exhaust)["workspace"]["path"])
                assert_stale_grant_rejected(ex_wt / "stale-grants/stale-grant-exhaust.json")
                assert work_blocked_events(req_exhaust) == []

                req_peer = create_recovery_request(
                    "peer",
                    "Recovery peer while backing off: must not wait behind retry backoff",
                )
                self.wait(req_peer, lambda: self.cli("result", "--request", req_peer)["result"], timeout=20)
                self.wait_idle(req_peer)

                # Wait for attempt 2 backoff (4s window), then restart arteld mid-backoff to verify durable budget preservation.
                self.wait(req_exhaust, lambda: any(
                    q["queue_reason"] == "setup_retry_backoff" and q["setup_retry_count"] == 2 and q["retry_after"] is not None
                    for q in self.stats("request", "--request", req_exhaust)["live"]["queued"]
                ), timeout=15)
                proc1.terminate()
                proc1.wait(timeout=10)

            with self.daemon() as proc2:
                # Post-restart: budget was preserved at 2 retries used, so only attempt 3 runs and then blocks cleanly.
                self.wait(req_exhaust, lambda: len(self.stats("request", "--request", req_exhaust)["live"]["blocked"]) == 1, timeout=15)
                assert (ex_wt / "exhaust-attempts").read_text(encoding="utf-8").strip() == "3"
                ex_inv = self.invocations(req_exhaust)
                assert len([i for i in ex_inv if i["event"] == "prompt"]) == 0, ex_inv
                assert len([i for i in ex_inv if i["event"] == "spawn"]) == 3, ex_inv
                assert len(work_blocked_events(req_exhaust)) == 1
                ex_ch = self.items("channel", req_exhaust)
                assert len(ex_ch) == 1 and "automatic retry budget exhausted (2 retries after 3 attempts)" in ex_ch[0]["text"], ex_ch
                ex_rel = self.stats("request", "--request", req_exhaust)["reliability"]
                assert ex_rel["total_turns"] == 3 and ex_rel["setup_only_attempts"] == 3 and ex_rel["prompted_turns"] == 0, ex_rel
                assert ex_rel["automatic_setup_retries"] == 2 and ex_rel["blocked_turns"] == 1, ex_rel
                assert ex_rel["by_recovery_mode"] == {"automatic_setup_retry": 2}, ex_rel

                # 3) Early unexplained exit 1 & permanent exit 78 without reply -> immediate block on attempt 1 with 0 retries.
                for slug, want_code in (("permanent_exit1", "code 1"), ("permanent_exit78", "code 78")):
                    req_early = create_recovery_request(slug, f"Recovery early exit {slug}: blocks immediately")
                    self.wait(req_early, lambda r=req_early: len(self.stats("request", "--request", r)["live"]["blocked"]) == 1, timeout=15)
                    early_inv = self.invocations(req_early)
                    assert len([i for i in early_inv if i["event"] == "spawn"]) == 1 and len([i for i in early_inv if i["event"] == "prompt"]) == 0, early_inv
                    assert len(work_blocked_events(req_early)) == 1
                    early_ch = self.items("channel", req_early)
                    assert len(early_ch) == 1 and want_code in early_ch[0]["text"], early_ch
                    early_rel = self.stats("request", "--request", req_early)["reliability"]
                    assert early_rel["total_turns"] == 1 and early_rel["setup_only_attempts"] == 1 and early_rel["prompted_turns"] == 0, early_rel
                    assert early_rel["automatic_setup_retries"] == 0 and early_rel["blocked_turns"] == 1, early_rel

                # 4) Permanent config error (model substitution) -> immediate block on attempt 1 with 0 retries.
                req_perm = create_recovery_request(
                    "permanent_config",
                    "Recovery permanent config: model substitution blocks immediately",
                )
                self.wait(req_perm, lambda: len(self.stats("request", "--request", req_perm)["live"]["blocked"]) == 1, timeout=15)
                perm_inv = self.invocations(req_perm)
                assert len([i for i in perm_inv if i["event"] == "spawn"]) == 1 and len([i for i in perm_inv if i["event"] == "prompt"]) == 0, perm_inv
                assert len(work_blocked_events(req_perm)) == 1
                perm_rel = self.stats("request", "--request", req_perm)["reliability"]
                assert perm_rel["total_turns"] == 1 and perm_rel["setup_only_attempts"] == 1 and perm_rel["prompted_turns"] == 0, perm_rel
                assert perm_rel["automatic_setup_retries"] == 0 and perm_rel["blocked_turns"] == 1, perm_rel

                # 5) Post-prompt timeout (coordinator before card creation) -> immediate block with 0 retries and no duplicate prompt.
                def assert_running_timeout_notice_text(text, participant, want_handoff, forbid_handoff):
                    for expected in (
                        f"ACP assignment {participant} blocked:",
                        "ACP turn timed out in running phase (prompt delivery and execution unconfirmed)",
                        want_handoff,
                        "turn outcome unknown",
                        "inspect the card, channel, workspace and any external actions before resuming",
                    ):
                        assert expected in text, (expected, text)
                    assert forbid_handoff not in text, (forbid_handoff, text)
                    for secret in (str(self.root), str(rec_repo), self.token.read_text().strip(), "developer-timeout-edit"):
                        assert secret not in text, (secret, text)

                req_to = create_recovery_request(
                    "post_prompt_timeout",
                    "Recovery post-prompt timeout: unknown outcome must never auto-retry",
                )
                self.wait(req_to, lambda: len(self.stats("request", "--request", req_to)["live"]["blocked"]) == 1, timeout=15)
                time.sleep(2.5)
                to_inv = self.invocations(req_to)
                assert len([i for i in to_inv if i["event"] == "spawn"]) == 1 and len([i for i in to_inv if i["event"] == "prompt"]) == 1, to_inv
                assert len(work_blocked_events(req_to)) == 1
                to_ch = self.items("channel", req_to)
                assert len(to_ch) == 1, to_ch
                assert_running_timeout_notice_text(to_ch[0]["text"], "coordinator", "no handoff recorded", "interim handoff")
                to_rel = self.stats("request", "--request", req_to)["reliability"]
                assert to_rel["total_turns"] == 1 and to_rel["setup_only_attempts"] == 0 and to_rel["prompted_turns"] == 1, to_rel
                assert to_rel["timeouts"] == 1 and to_rel["automatic_setup_retries"] == 0 and to_rel["blocked_turns"] == 1, to_rel

                # 6) Developer running timeout after editing worktree file before handoff -> preserves edit, 1 dev attempt, 1 block.
                req_dev_to = create_recovery_request(
                    "dev_post_prompt_timeout",
                    "Recovery dev post-prompt timeout: preserve worktree edit without retrying developer",
                )
                cursor = self.root / "private" / "developer-timeout.cursor"
                watched = self.cli("watch", "--request", req_dev_to, "--until", "attention", "--cursor-file", cursor)
                assert watched["request_id"] == req_dev_to and watched["kind"] == "work_blocked", watched
                saved = json.loads(cursor.read_text(encoding="utf-8"))
                assert saved["request_id"] == req_dev_to and saved["instance_id"] == watched["instance_id"], saved
                assert saved["last_seq"] == watched["seq"] and saved["last_event_id"] == watched["event_id"], saved
                time.sleep(2.5)
                dev_card, = self.items("cards", req_dev_to)
                dev_id = dev_card["id"]
                assert dev_card["state"] == "development" and dev_card["revision"] == "", dev_card
                dev_ws = self.workspace(req_dev_to)
                dev_wt = Path(dev_ws["path"])
                assert (dev_wt / "README.txt").read_text(encoding="utf-8") == "base\ndeveloper-timeout-edit\n"
                assert self.git_in(dev_wt, "status", "--porcelain", "--", "README.txt") == " M README.txt\n"
                assert self.git_in(rec_repo, "rev-parse", "HEAD").strip() == rec_base
                assert self.git_in(rec_repo, "status", "--porcelain") == ""
                assert (rec_repo / "README.txt").read_text(encoding="utf-8") == "base\n"

                dev_inv = self.invocations(req_dev_to)
                coord_dev_inv = [i for i in dev_inv if i["role"] == "coordinator"]
                worker_dev_inv = [i for i in dev_inv if i["role"] == dev_id]
                assert len([i for i in coord_dev_inv if i["event"] == "spawn"]) == 1, coord_dev_inv
                assert len([i for i in coord_dev_inv if i["event"] == "prompt"]) == 1, coord_dev_inv
                assert len([i for i in worker_dev_inv if i["event"] == "spawn"]) == 1, worker_dev_inv
                assert len([i for i in worker_dev_inv if i["event"] == "prompt"]) == 1, worker_dev_inv
                assert len(dev_inv) == 4, dev_inv
                assert self.turns(req_dev_to) == ["coordinator", dev_id]

                dev_wb = work_blocked_events(req_dev_to)
                assert len(dev_wb) == 1 and dev_wb[0]["block_source"] == "acp" and dev_wb[0]["participant"] == dev_id, dev_wb
                assert watched == dev_wb[0], (watched, dev_wb)
                for private in ("developer-timeout-edit", "turn outcome unknown", str(self.root), self.token.read_text().strip()):
                    assert private not in json.dumps(watched), watched
                dev_ch = self.items("channel", req_dev_to)
                assert len(dev_ch) == 1 and dev_ch[0]["author"] == "arteld" and dev_ch[0]["recipient"] == "owner", dev_ch
                assert_running_timeout_notice_text(dev_ch[0]["text"], dev_id, "no handoff recorded", "interim handoff")
                dev_stats = self.stats("request", "--request", req_dev_to)
                assert dev_stats["live"]["running"] == [] and dev_stats["live"]["queued"] == [], dev_stats["live"]
                assert len(dev_stats["live"]["blocked"]) == 1 and dev_stats["live"]["blocked"][0]["participant"] == dev_id, dev_stats["live"]
                dev_rel = dev_stats["reliability"]
                assert dev_rel["total_turns"] == 2 and dev_rel["setup_only_attempts"] == 0 and dev_rel["prompted_turns"] == 2, dev_rel
                assert dev_rel["timeouts"] == 1 and dev_rel["automatic_setup_retries"] == 0 and dev_rel["blocked_turns"] == 1, dev_rel

                # 7) Interim action (card creation) without confirmed completion before timeout -> blocks with interim handoff status.
                req_interim = create_recovery_request(
                    "interim_card_timeout",
                    "Recovery interim card timeout: interim handoff without completion must block",
                )
                self.wait(req_interim, lambda: len(self.stats("request", "--request", req_interim)["live"]["blocked"]) == 1, timeout=15)
                interim_cards = self.items("cards", req_interim)
                assert len(interim_cards) == 1 and interim_cards[0]["state"] == "planned", interim_cards
                interim_inv = self.invocations(req_interim)
                assert len([i for i in interim_inv if i["role"] == "coordinator" and i["event"] == "prompt"]) == 1, interim_inv
                assert [i for i in interim_inv if i["role"] != "coordinator"] == [], interim_inv
                assert len(work_blocked_events(req_interim)) == 1
                interim_ch = self.items("channel", req_interim)
                assert len(interim_ch) == 1, interim_ch
                assert_running_timeout_notice_text(
                    interim_ch[0]["text"],
                    "coordinator",
                    "interim handoff recorded without confirmed completion",
                    "no handoff recorded",
                )

                # 8) Confirmed handoff (move to review) before prompt timeout -> submission preserved without block or duplicate developer prompt.
                req_confirmed = create_recovery_request(
                    "confirmed_handoff_timeout",
                    "Recovery confirmed handoff timeout: lost response after review submission must finish cleanly",
                )
                conf_res = self.wait(req_confirmed, lambda: self.cli("result", "--request", req_confirmed)["result"], timeout=25)
                self.wait_idle(req_confirmed)
                conf_card, = self.items("cards", req_confirmed)
                assert conf_card["state"] == "done" and conf_card["revision"] == conf_res["revision"], (conf_card, conf_res)
                assert work_blocked_events(req_confirmed) == []
                assert self.items("channel", req_confirmed) == []
                conf_inv = self.invocations(req_confirmed)
                assert len([i for i in conf_inv if i["role"] == conf_card["id"] and i["event"] == "prompt"]) == 1, conf_inv
                assert len([i for i in conf_inv if i["role"] == "coordinator" and i["event"] == "prompt"]) == 2, conf_inv
                conf_rel = self.stats("request", "--request", req_confirmed)["reliability"]
                assert conf_rel["total_turns"] == 3 and conf_rel["prompted_turns"] == 3 and conf_rel["timeouts"] == 1 and conf_rel["blocked_turns"] == 0, conf_rel
                assert self.git_in(rec_repo, "show", f"{conf_res['revision']}:recovery-{conf_card['id']}.txt").startswith("Recovery confirmed handoff timeout:")

                proc2.terminate()
                proc2.wait(timeout=10)

            with self.daemon():
                # 9) After daemon restart: peer work proceeds normally, while prior running-timeout blocks never resume or duplicate,
                #    and the developer's uncommitted worktree edit remains intact.
                req_peer_after = create_recovery_request(
                    "peer_after_timeout",
                    "Recovery peer after timeout restart: scheduler skips existing blocks",
                )
                self.wait(req_peer_after, lambda: self.cli("result", "--request", req_peer_after)["result"], timeout=20)
                self.wait_idle(req_peer_after)

                assert (dev_wt / "README.txt").read_text(encoding="utf-8") == "base\ndeveloper-timeout-edit\n"
                assert self.git_in(dev_wt, "status", "--porcelain", "--", "README.txt") == " M README.txt\n"
                assert self.git_in(rec_repo, "rev-parse", "HEAD").strip() == rec_base
                assert self.git_in(rec_repo, "status", "--porcelain") == ""
                assert (rec_repo / "README.txt").read_text(encoding="utf-8") == "base\n"
                assert self.invocations(req_dev_to) == dev_inv
                assert self.turns(req_dev_to) == ["coordinator", dev_id]
                assert len(work_blocked_events(req_dev_to)) == 1
                assert self.items("channel", req_dev_to) == dev_ch
                dev_stats_after = self.stats("request", "--request", req_dev_to)
                assert dev_stats_after["live"]["running"] == [] and dev_stats_after["live"]["queued"] == [], dev_stats_after["live"]
                assert len(dev_stats_after["live"]["blocked"]) == 1 and dev_stats_after["live"]["blocked"][0]["participant"] == dev_id, dev_stats_after["live"]
                assert dev_stats_after["reliability"] == dev_rel, (dev_stats_after["reliability"], dev_rel)

                assert self.invocations(req_to) == to_inv
                assert len(work_blocked_events(req_to)) == 1
                assert self.items("channel", req_to) == to_ch

                assert self.invocations(req_interim) == interim_inv
                assert len(work_blocked_events(req_interim)) == 1
                assert self.items("channel", req_interim) == interim_ch
        finally:
            self.config = saved_config

    def verify_parallel_project_requests(self):
        par_repo = self.root / "parallel-repo"
        seq_repo = self.root / "parallel-seq-revmux-repo"
        for repo in (par_repo, seq_repo):
            repo.mkdir(mode=0o700)
            self.git_in(repo, "init", "-q")
            (repo / "README.txt").write_text("base\n", encoding="utf-8")
            self.git_in(repo, "add", "README.txt")
            self.git_in(repo, "-c", "user.name=Owner", "-c", "user.email=owner@example.invalid", "commit", "-qm", "base")
        par_base = self.git_in(par_repo, "rev-parse", "HEAD").strip()
        seq_base = self.git_in(seq_repo, "rev-parse", "HEAD").strip()

        with self.daemon(configured=False):
            par_proj = self.projects_cli("register", "--name", "Parallel limit 2", "--root", str(par_repo))["id"]
            seq_proj = self.projects_cli("register", "--name", "Sequential revmux limit 1", "--root", str(seq_repo),
                                         "--review-mode", "revmux")["id"]

        par_config = self.root / "private/acp-parallel.json"
        par_cmd = [sys.executable, "-B", str(AGENT), "parallel-e2e", str(self.invocation_log), str(self.parallel_sync)]
        base_profiles = {
            role: {"command": par_cmd, "home": str(self.root / role), "model": model}
            for role, model in (("coordinator", "gpt-6.2-astra"), ("developer", "gemini-pro-orchestrator-neon"))
        }
        base_profiles["coordinator"]["level"] = {"id": "reasoning_effort", "value": "high"}
        par_profiles = dict(base_profiles)
        par_profiles["max_concurrent_requests"] = 2
        seq_profiles = dict(base_profiles)
        seq_profiles["review"] = {
            "binary": str(self.root / "bin/fake-revmux"),
            "config_dir": str(self.root / "revmux-config"),
            "home": str(self.root / "revmux-home"),
            "path_dirs": [str(Path(sys.executable).parent)],
            "timeout_seconds": 30,
            "initial_profile": "hybrid",
            "confirm_profile": "hybrid-final",
            "max_rounds": 3,
        }
        par_config.write_text(json.dumps({
            "artelctl": str(BIN / "artelctl"),
            "turn_timeout_seconds": 30,
            "projects": {par_proj: par_profiles, seq_proj: seq_profiles},
        }), encoding="utf-8")
        par_config.chmod(0o600)

        def parse_intervals(req_ids):
            entries = [json.loads(line) for line in self.parallel_timeline.read_text(encoding="utf-8").splitlines() if line]
            open_by_id = {}
            intervals = []
            for ev in entries:
                if ev["event"] == "daemon_kill":
                    kill_ts = ev["ts"]
                    for _tid, (start, rid, rrole) in open_by_id.items():
                        intervals.append((start, max(start, kill_ts), rid, rrole))
                    open_by_id.clear()
                    continue
                rid = ev["request_id"]
                if rid not in req_ids:
                    continue
                tid = ev["turn_id"]
                if ev["event"] in ("turn_start", "revmux_start"):
                    assert tid not in open_by_id, f"duplicate open turn_id {tid}"
                    open_by_id[tid] = (ev["ts"], rid, ev["role"])
                elif ev["event"] in ("turn_end", "revmux_end"):
                    opened = open_by_id.pop(tid, None)
                    assert opened is not None, f"turn_end without matching start for {tid}"
                    start, orid, orole = opened
                    intervals.append((start, max(start, ev["ts"]), orid, orole))
            assert not open_by_id, f"unclosed timeline intervals: {open_by_id}"
            return intervals

        def peak_concurrency(intervals):
            points = []
            for start, end, _rid, _rrole in intervals:
                points.append((start, 1))
                points.append((end, -1))
            # Process ends before starts on exact timestamp ties.
            points.sort(key=lambda item: (item[0], item[1]))
            cur = peak = 0
            for _ts, delta in points:
                cur += delta
                peak = max(peak, cur)
            return peak

        saved_config = self.config
        self.config = par_config
        try:
            with self.daemon() as proc1:
                req_a = self.cli("create", "--project", par_proj, "--goal", "Parallel A: asks owner then finishes")["id"]
                req_b = self.cli("create", "--project", par_proj, "--goal", "Parallel B: overlaps A and C")["id"]
                req_c = self.cli("create", "--project", par_proj, "--goal", "Parallel C: waits then takes A slot")["id"]
                for req_id in (req_a, req_b, req_c):
                    self.notif_cli("bind", "--request", req_id, "--client", "agterm", "--session", str(uuid.uuid4()))

                # 1) Both A and B run concurrently while C waits in queued.
                self.wait(req_a, lambda: (self.parallel_sync / "entered-Parallel A").exists() and (self.parallel_sync / "entered-Parallel B").exists(), timeout=20)
                assert not (self.parallel_sync / "entered-Parallel C").exists(), "C started above limit 2"
                live_ab = self.stats("project", "--project", par_proj)["live"]
                assert live_ab["counts"]["running_assignments"] == 2, live_ab
                assert {item["request_id"] for item in live_ab["running"]} == {req_a, req_b}, live_ab
                assert live_ab["counts"]["queued_assignments"] == 1, live_ab
                assert {item["request_id"] for item in live_ab["queued"]} == {req_c}, live_ab

                # Keep A and B overlapping long enough to guarantee total_ms > wall_clock_active_ms.
                time.sleep(0.25)
                (self.parallel_sync / "release-Parallel A-coord").touch()

                # 2) A asks owner and releases its slot; C immediately starts alongside B while A waits for owner.
                dec_a, = self.wait(req_a, lambda: self.items("decisions", req_a), timeout=15)
                assert dec_a["choice"] == "" and dec_a["options"] == ["fast", "safe"], dec_a
                self.wait(req_c, lambda: (self.parallel_sync / "entered-Parallel C").exists(), timeout=15)
                live_bc = self.stats("project", "--project", par_proj)["live"]
                assert live_bc["counts"]["running_assignments"] == 2, live_bc
                assert {item["request_id"] for item in live_bc["running"]} == {req_b, req_c}, live_bc
                assert live_bc["counts"]["waiting_for_owner_requests"] == 1, live_bc
                assert live_bc["waiting_for_owner"][0]["request_id"] == req_a, live_bc

                # 3) Release B and C coordinators so B and C developers commit concurrently and hand off to review.
                (self.parallel_sync / "release-Parallel B-coord").touch()
                (self.parallel_sync / "release-Parallel C-coord").touch()
                self.wait(req_b, lambda: (self.parallel_sync / "handed-off-Parallel B").exists() and (self.parallel_sync / "handed-off-Parallel C").exists(), timeout=20)

                # Answer A's decision and hard-restart arteld while B and C developers are paused after durable handoff.
                self.cli("answer", "--request", req_a, "--decision", dec_a["id"], "--choice", "safe")
                proc1.kill()
                proc1.wait(timeout=5)
                with open(self.parallel_timeline, "a", encoding="utf-8") as tl:
                    tl.write(json.dumps({"event": "daemon_kill", "ts": time.time()}) + "\n")

            with self.daemon():
                # 4) After restart: limit 2 is respected, no duplicate turns/commits/cards, all 3 finish cleanly.
                for req_id in (req_a, req_b, req_c):
                    self.wait(req_id, lambda r=req_id: self.cli("result", "--request", r)["result"], timeout=30)
                self.wait(req_a, lambda: self.stats("project", "--project", par_proj)["live"]["counts"]["running_assignments"] == 0, timeout=15)

                par_stats = self.stats("project", "--project", par_proj)
                assert par_stats["flow"]["requests_completed"] == 3, par_stats["flow"]
                assert par_stats["reliability"]["blocked_turns"] == 0, par_stats["reliability"]
                total_ms = par_stats["effort"]["total"]["total_ms"]
                wall_ms = par_stats["effort"]["total"]["wall_clock_active_ms"]
                assert total_ms is not None and wall_ms is not None and total_ms > wall_ms, (total_ms, wall_ms)

                coord_groups = self.stats("agents", "--project", par_proj, "--role", "coordinator")["groups"]
                dev_groups = self.stats("agents", "--project", par_proj, "--role", "developer")["groups"]
                assert len(coord_groups) == 1 and len(dev_groups) == 1, (coord_groups, dev_groups)

                par_intervals = parse_intervals({req_a, req_b, req_c})
                assert peak_concurrency(par_intervals) == 2, par_intervals
                for req_id in (req_a, req_b, req_c):
                    per_req = [iv for iv in par_intervals if iv[2] == req_id]
                    assert peak_concurrency(per_req) == 1, (req_id, per_req)

                expected_payloads = {
                    req_a: ("Parallel A", "base\nparallel-a:safe\n", 4, {"decision_requested", "request_completed"}),
                    req_b: ("Parallel B", "base\nparallel-b\n", 3, {"request_completed"}),
                    req_c: ("Parallel C", "base\nparallel-c\n", 3, {"request_completed"}),
                }
                seen_revs = set()
                seen_paths = set()
                for req_id, (tag, want_text, want_turns, want_notif_kinds) in expected_payloads.items():
                    outcome = self.cli("result", "--request", req_id)
                    ws = outcome["workspace"]
                    res = outcome["result"]
                    assert ws["base_revision"] == par_base and ws["branch"] == f"artel/request/{req_id}", ws
                    assert ws["path"] not in seen_paths and res["revision"] not in seen_revs
                    seen_paths.add(ws["path"])
                    seen_revs.add(res["revision"])
                    cards = self.items("cards", req_id)
                    assert len(cards) == 1 and cards[0]["state"] == "done" and cards[0]["revision"] == res["revision"], cards
                    assert len(self.turns(req_id)) == want_turns, (req_id, self.turns(req_id))
                    assert self.git_in(par_repo, "rev-list", "--count", f"{par_base}..{res['revision']}").strip() == "1"
                    assert self.git_in(par_repo, "show", f"{res['revision']}:parallel-shared.txt") == want_text
                    channel = self.items("channel", req_id)
                    assert len(channel) == 1, (req_id, channel)
                    assert channel[0]["request_id"] == req_id and channel[0]["author"] == "coordinator", channel[0]
                    assert channel[0]["recipient"] == cards[0]["id"], (cards[0]["id"], channel[0])
                    assert channel[0]["text"] == f"Channel note for {tag} ({req_id})", channel[0]
                    for other_id, (other_tag, _, _, _) in expected_payloads.items():
                        if other_id != req_id:
                            assert other_id not in channel[0]["text"] and other_tag not in channel[0]["text"], channel[0]
                    decs = self.items("decisions", req_id)
                    if req_id == req_a:
                        assert len(decs) == 1 and decs[0]["choice"] == "safe" and decs[0]["request_id"] == req_a, decs
                    else:
                        assert decs == [], decs
                    evs = self.cli("events", "--request", req_id, "--limit", "100")["events"]
                    assert all(ev["request_id"] == req_id for ev in evs), evs
                    assert any(ev["kind"] == "request_completed" for ev in evs), evs
                    notifs = self.notif_cli("list", "--request", req_id)["notifications"]
                    assert all(n["request_id"] == req_id for n in notifs), notifs
                    assert {n["kind"] for n in notifs} == want_notif_kinds, (req_id, notifs)
                assert self.git_in(par_repo, "rev-parse", "HEAD").strip() == par_base
                assert self.git_in(par_repo, "status", "--porcelain") == ""

                # 5) Limit 1 (default) with revmux: active ACP turns and revmux reviews never overlap.
                seq1 = self.cli("create", "--project", seq_proj, "--goal", "ParallelSeq 1: first sequential revmux")["id"]
                seq2 = self.cli("create", "--project", seq_proj, "--goal", "ParallelSeq 2: second sequential revmux")["id"]
                for req_id in (seq1, seq2):
                    self.wait(req_id, lambda r=req_id: self.cli("result", "--request", r)["result"], timeout=45)
                self.wait(seq1, lambda: self.stats("project", "--project", seq_proj)["live"]["counts"]["running_assignments"] == 0, timeout=15)

                for req_id in (seq1, seq2):
                    revs = self.items("reviews", req_id)
                    assert len(revs) == 1 and revs[0]["state"] == "passed", (req_id, revs)
                seq_intervals = parse_intervals({seq1, seq2})
                assert any(iv[3] == "revmux" for iv in seq_intervals), seq_intervals
                assert peak_concurrency(seq_intervals) == 1, seq_intervals
                seq_stats = self.stats("project", "--project", seq_proj)
                assert seq_stats["effort"]["total"]["total_ms"] == seq_stats["effort"]["total"]["wall_clock_active_ms"], seq_stats["effort"]["total"]
                assert self.git_in(seq_repo, "rev-parse", "HEAD").strip() == seq_base
                assert self.git_in(seq_repo, "status", "--porcelain") == ""
        finally:
            self.config = saved_config

    def epic_cli_raw(self, command, *args, endpoint=None):
        ep = endpoint or self.endpoint
        return subprocess.run(
            [BIN / "artelctl", "epic-goals", command, "--endpoint", ep, "--token-file", str(self.token), *args],
            env=self.env, text=True, capture_output=True, timeout=30, check=False,
        )

    def epic_cli(self, command, *args, endpoint=None):
        res = self.epic_cli_raw(command, *args, endpoint=endpoint)
        assert res.returncode == 0, (command, args, res.returncode, res.stdout, res.stderr)
        assert res.stderr == "", (command, args, res.stderr)
        return json.loads(res.stdout)

    def _run_with_dropped_response(self, command, *args):
        """Forward one owner CLI POST to arteld, assert 200 committed, then drop the socket."""
        target_host, target_port_s = self.endpoint.removeprefix("https://").split(":")
        target_port = int(target_port_s)
        committed = {}

        srv = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
        srv.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
        srv.bind(("127.0.0.1", 0))
        proxy_port = srv.getsockname()[1]
        srv.listen(1)
        tls = fixture_tls(srv, (target_host, target_port))

        def forward_and_drop():
            try:
                client, _ = srv.accept()
                client = tls.wrap_socket(client, server_side=True)
                try:
                    raw = b""
                    while b"\r\n\r\n" not in raw:
                        chunk = client.recv(65536)
                        if not chunk:
                            return
                        raw += chunk
                    head, rest = raw.split(b"\r\n\r\n", 1)
                    cl = 0
                    req_lines = head.decode("iso-8859-1").split("\r\n")
                    method, req_path, _ = req_lines[0].split(" ", 2)
                    headers = {}
                    for hline in req_lines[1:]:
                        k, v = hline.split(":", 1)
                        headers[k.strip()] = v.strip()
                        if k.strip().lower() == "content-length":
                            cl = int(v.strip())
                    while len(rest) < cl:
                        chunk = client.recv(65536)
                        if not chunk:
                            break
                        rest += chunk
                    headers["Host"] = f"{target_host}:{target_port}"
                    conn = VerifiedHTTPSConnection(target_host, target_port, timeout=15)
                    try:
                        conn.request(method, req_path, rest[:cl], headers)
                        resp = conn.getresponse()
                        committed["status"] = resp.status
                        committed["body"] = resp.read().decode("utf-8")
                    finally:
                        conn.close()
                finally:
                    # Drop the response without replying so CLI reports unknown outcome with retry key.
                    client.close()
            finally:
                srv.close()

        t = threading.Thread(target=forward_and_drop, daemon=True)
        t.start()
        res = self.epic_cli_raw(command, *args, endpoint=f"https://127.0.0.1:{proxy_port}")
        t.join(timeout=15)
        assert not t.is_alive(), "drop proxy thread hung"
        assert committed.get("status") == 200, committed
        return res, json.loads(committed["body"])

    def _sqlite_count(self, query, params=()):
        conn = sqlite3.connect(f"file:{self.root / 'db/artel.sqlite'}?mode=ro", uri=True)
        try:
            row = conn.execute(query, params).fetchone()
            return row[0] if row else 0
        finally:
            conn.close()

    def _sqlite_rows(self, query, params=()):
        conn = sqlite3.connect(f"file:{self.root / 'db/artel.sqlite'}?mode=ro", uri=True)
        try:
            return conn.execute(query, params).fetchall()
        finally:
            conn.close()

    def _wait_epic(self, predicate, timeout=30):
        deadline = time.monotonic() + timeout
        while time.monotonic() < deadline:
            val = predicate()
            if val:
                return val
            time.sleep(0.1)
        raise AssertionError("timed out waiting for epic research condition")

    def verify_epic_research_e2e(self):
        """End-to-end verification of Epic 16 stage 2C on real arteld/artelctl in native research mode."""
        epic_repo = self.root / "epic-research-repo"
        epic_coord_home = self.root / "epic-research-coord"
        epic_dev_home = self.root / "epic-research-dev"
        epic_res_home = self.root / "epic-research-native"
        epic_res_refuse_home = self.root / "epic-research-refuse"
        for d in (epic_repo, epic_coord_home, epic_dev_home, epic_res_home, epic_res_refuse_home):
            d.mkdir(mode=0o700)
        epic_res_policy = epic_res_home / "policy.toml"
        epic_res_policy.write_text('sandbox = "read-only"\n', encoding="utf-8")
        epic_res_policy.chmod(0o600)
        epic_res_refuse_policy = epic_res_refuse_home / "policy.toml"
        epic_res_refuse_policy.write_text('sandbox = "read-only"\n', encoding="utf-8")
        epic_res_refuse_policy.chmod(0o600)
        self.git_in(epic_repo, "init", "-q")
        (epic_repo / "README.txt").write_text("epic-research-base\n", encoding="utf-8")
        self.git_in(epic_repo, "add", "README.txt")
        self.git_in(epic_repo, "-c", "user.name=Owner", "-c", "user.email=owner@example.invalid", "commit", "-qm", "base")
        epic_base = self.git_in(epic_repo, "rev-parse", "HEAD").strip()

        # Copy agent.py as a standalone executable outside project and protected daemon roots.
        agent_exec = self.root / "bin/epic-research-agent"
        shutil.copyfile(AGENT, agent_exec)
        first_line = agent_exec.read_text(encoding="utf-8").splitlines()[0]
        assert first_line == "#!/usr/bin/python3", first_line
        agent_exec.chmod(0o700)

        with self.daemon(configured=False):
            epic_proj = self.projects_cli("register", "--name", "Epic Research E2E", "--root", str(epic_repo))["id"]

        epic_profiles = {
            "max_concurrent_requests": 1,
            "research": {
                "mode": "native",
                "trusted_adapter": True,
                "profile": {
                    "command": [str(agent_exec), "epic-research-e2e"],
                    "home": str(epic_res_home),
                    "model": "gpt-6.2-astra",
                    "level": {"id": "reasoning_effort", "value": "high"},
                },
                "sandbox_option": {"id": "mode", "value": "permission-profile:artel-research"},
                "policy_file": str(epic_res_policy),
            },
            "coordinator": {
                "command": [str(agent_exec), "epic-research-e2e"],
                "home": str(epic_coord_home),
                "model": "gpt-6.2-astra",
                "level": {"id": "reasoning_effort", "value": "high"},
            },
            "developer": {
                "command": [str(agent_exec), "epic-research-e2e"],
                "home": str(epic_dev_home),
                "model": "gemini-pro-orchestrator-neon",
            },
        }
        epic_cfg = self.root / "private/acp-epic-research.json"
        epic_cfg.write_text(json.dumps({
            "artelctl": str(BIN / "artelctl"),
            "turn_timeout_seconds": 60,
            "projects": {epic_proj: epic_profiles},
        }), encoding="utf-8")
        epic_cfg.chmod(0o600)

        refuse_profiles = {
            **epic_profiles,
            "research": {
                "mode": "native",
                "trusted_adapter": True,
                "profile": {
                    "command": [str(agent_exec), "epic-research-refuse-sandbox"],
                    "home": str(epic_res_refuse_home),
                    "model": "gpt-6.2-astra",
                    "level": {"id": "reasoning_effort", "value": "high"},
                },
                "sandbox_option": {"id": "mode", "value": "permission-profile:artel-research"},
                "policy_file": str(epic_res_refuse_policy),
            },
        }
        refuse_cfg = self.root / "private/acp-epic-refuse.json"
        refuse_cfg.write_text(json.dumps({
            "artelctl": str(BIN / "artelctl"),
            "turn_timeout_seconds": 60,
            "projects": {epic_proj: refuse_profiles},
        }), encoding="utf-8")
        refuse_cfg.chmod(0o600)

        missing_proj_cfg = self.root / "private/acp-epic-missing.json"
        missing_proj_cfg.write_text(json.dumps({
            "artelctl": str(BIN / "artelctl"),
            "turn_timeout_seconds": 60,
            "projects": {self.project: epic_profiles},
        }), encoding="utf-8")
        missing_proj_cfg.chmod(0o600)

        saved_config = self.config
        self.config = epic_cfg
        try:
            # 1) Full owner demo: create -> research v1 -> changes_requested -> research v2 ->
            #    approve with dropped response & restart -> 2 IDs, B waits for A, epic_work verified.
            with self.daemon():
                goal = self.epic_cli(
                    "create", "--project", epic_proj,
                    "--brief", "Revoke active user sessions on password reset",
                    "--epic-key", "session-revoke",
                )
                goal_id = goal["id"]
                initial_view = self.epic_cli("show", "--project", epic_proj, "--goal", goal_id)
                assert initial_view.get("research") is None and initial_view["versions"] == [] and initial_view["requests"] == [], initial_view

                key_r1 = str(uuid.uuid4())
                first_res = self.epic_cli_raw(
                    "research", "--project", epic_proj, "--goal", goal_id,
                    "--expected-version", "0", "--request-id", key_r1,
                )
                assert first_res.returncode == 0 and first_res.stderr == "", (first_res.returncode, first_res.stdout, first_res.stderr)
                att1 = json.loads(first_res.stdout)
                assert att1["state"] == "queued" and att1["base_sha"] == epic_base and att1["expected_version"] == 0, att1

                v1 = self._wait_epic(
                    lambda: (lambda v: v if v.get("research") and v["research"]["state"] == "proposed" and v["goal"]["current_version"] == 1 else None)(
                        self.epic_cli("show", "--project", epic_proj, "--goal", goal_id)
                    ),
                    timeout=30,
                )
                assert v1["research"]["attempt_id"] == att1["attempt_id"] and v1["research"]["produced_version"] == 1, v1["research"]
                assert v1["versions"][0]["created_by"] == "coordinator", v1["versions"][0]
                assert v1["versions"][0]["research_turn_id"] == att1["attempt_id"], v1["versions"][0]
                assert v1["versions"][0]["research_base_sha"] == epic_base, v1["versions"][0]
                assert v1["requests"] == [], "requests must not be created before owner approval"
                assert self.git_in(epic_repo, "branch", "--list", "artel/request/*").strip() == ""

                feedback = "Проверь также уже открытую сессию"
                self.epic_cli(
                    "decide", "--project", epic_proj, "--goal", goal_id,
                    "--expected-version", "1", "--decision", "changes_requested",
                    "--comment", feedback,
                )
                after_return = self.epic_cli("show", "--project", epic_proj, "--goal", goal_id)
                assert after_return["research"]["attempt_id"] == att1["attempt_id"], "decision must not auto-start research"

                key_r2 = str(uuid.uuid4())
                att2 = self.epic_cli(
                    "research", "--project", epic_proj, "--goal", goal_id,
                    "--expected-version", "1", "--request-id", key_r2,
                )
                assert att2["attempt_id"] != att1["attempt_id"] and att2["expected_version"] == 1, att2

                v2 = self._wait_epic(
                    lambda: (lambda v: v if v.get("research") and v["research"]["state"] == "proposed" and v["goal"]["current_version"] == 2 else None)(
                        self.epic_cli("show", "--project", epic_proj, "--goal", goal_id)
                    ),
                    timeout=30,
                )
                assert v2["research"]["attempt_id"] == att2["attempt_id"] and v2["research"]["produced_version"] == 2, v2["research"]
                assert len(v2["versions"]) == 2
                ver2 = v2["versions"][1]
                assert ver2["created_by"] == "coordinator" and ver2["research_turn_id"] == att2["attempt_id"] and ver2["research_base_sha"] == epic_base, ver2
                assert any(feedback in c["check"] for c in ver2["criteria"]), ver2["criteria"]
                assert ver2["diff"]["from_version"] == 1 and len(ver2["diff"]["affected_items"]) == 2, ver2["diff"]
                assert self._sqlite_count("SELECT count(*) FROM epic_research_attempts WHERE goal_id=?", (goal_id,)) == 2

                # Hold the sole project slot before dropped-response approval so req_a cannot
                # start and get interrupted by daemon shutdown before restart replay.
                hold_approve = self.cli("create", "--project", epic_proj, "--goal", "HoldSlot: hold slot during approve")["id"]
                ws_hold_approve = self.wait(hold_approve, lambda: (lambda w: w if w and w["state"] == "ready" else None)(self.cli("show", "--request", hold_approve)["workspace"]), timeout=15)
                self.wait(hold_approve, (Path(ws_hold_approve["path"]) / "hold-entered").exists, timeout=15)

                # Approve v2 with dropped response, then restart daemon and replay approval key.
                approve_key = str(uuid.uuid4())
                approve_args = (
                    "--project", epic_proj, "--goal", goal_id,
                    "--expected-version", "2", "--decision", "approved",
                    "--request-id", approve_key,
                )
                dropped_res, committed_approve = self._run_with_dropped_response("decide", *approve_args)
                assert dropped_res.returncode == 1 and approve_key in dropped_res.stderr, (dropped_res.returncode, dropped_res.stderr)
                assert len(committed_approve["requests"]) == 2, committed_approve

            with self.daemon():
                replayed_approve = self.epic_cli("decide", *approve_args)
                assert replayed_approve == committed_approve, (replayed_approve, committed_approve)
                by_key = {link["delivery_item_key"]: link["request_id"] for link in replayed_approve["requests"]}
                assert set(by_key.keys()) == {"revoke-access", "audit-log"}, by_key
                req_a, req_b = by_key["revoke-access"], by_key["audit-log"]

                # Wait for both A and B to finish; agent.py asserts epic_work v2 on both roles.
                res_a = self.wait(req_a, lambda: self.cli("result", "--request", req_a)["result"], timeout=30)
                res_b = self.wait(req_b, lambda: self.cli("result", "--request", req_b)["result"], timeout=30)
                assert res_a["epic_goal_version"] == 2 and res_b["epic_goal_version"] == 2, (res_a, res_b)
                core_turns_a = self._sqlite_rows(
                    "SELECT role, claimed_at, ended_at FROM acp_turns WHERE request_id=? ORDER BY rowid",
                    (req_a,),
                )
                core_turns_b = self._sqlite_rows(
                    "SELECT role, claimed_at, ended_at FROM acp_turns WHERE request_id=? ORDER BY rowid",
                    (req_b,),
                )
                assert {"coordinator", "developer"}.issubset({r[0] for r in core_turns_a}), core_turns_a
                assert {"coordinator", "developer"}.issubset({r[0] for r in core_turns_b}), core_turns_b
                # Core ordering proof: B's first turn was claimed strictly after A recorded its closed result.
                b_first_claimed = datetime.fromisoformat(core_turns_b[0][1].replace("Z", "+00:00"))
                a_result_at = datetime.fromisoformat(res_a["created_at"].replace("Z", "+00:00"))
                assert b_first_claimed >= a_result_at, (core_turns_b[0][1], res_a["created_at"])
                assert self._sqlite_count("SELECT count(*) FROM epic_research_attempts WHERE goal_id=?", (goal_id,)) == 2

                # 2) Lost response after enqueue + restart without ACP -> visible reason, old key replays,
                #    then restart without project profile -> visible reason, then restore & retry with new key.
                hold1 = self.cli("create", "--project", epic_proj, "--goal", "HoldSlot: keep queue busy")["id"]
                ws_hold1 = self.wait(hold1, lambda: (lambda w: w if w and w["state"] == "ready" else None)(self.cli("show", "--request", hold1)["workspace"]), timeout=15)
                self.wait(hold1, (Path(ws_hold1["path"]) / "hold-entered").exists, timeout=15)

                g_no_acp = self.epic_cli("create", "--project", epic_proj, "--brief", "Restart without ACP")["id"]
                k_no_acp = str(uuid.uuid4())
                drop_no_acp, rec_no_acp = self._run_with_dropped_response(
                    "research", "--project", epic_proj, "--goal", g_no_acp,
                    "--expected-version", "0", "--request-id", k_no_acp,
                )
                assert drop_no_acp.returncode == 1 and k_no_acp in drop_no_acp.stderr, drop_no_acp.stderr
                assert rec_no_acp["state"] == "queued", rec_no_acp

            # Restart WITHOUT --acp-config: queued attempt reconciles to failed/acp_not_configured; old key still replays.
            with self.daemon(configured=False):
                v_no_acp = self.epic_cli("show", "--project", epic_proj, "--goal", g_no_acp)
                assert v_no_acp["research"]["state"] == "failed" and v_no_acp["research"]["reason_code"] == "acp_not_configured", v_no_acp["research"]
                replay_no_acp = self.epic_cli(
                    "research", "--project", epic_proj, "--goal", g_no_acp,
                    "--expected-version", "0", "--request-id", k_no_acp,
                )
                assert replay_no_acp == rec_no_acp, (replay_no_acp, rec_no_acp)

            # Enqueue another queued attempt while slot is held, then restart with ACP config MISSING this project.
            with self.daemon():
                hold2 = self.cli("create", "--project", epic_proj, "--goal", "HoldSlot: keep queue busy 2")["id"]
                ws_hold2 = self.wait(hold2, lambda: (lambda w: w if w and w["state"] == "ready" else None)(self.cli("show", "--request", hold2)["workspace"]), timeout=15)
                self.wait(hold2, (Path(ws_hold2["path"]) / "hold-entered").exists, timeout=15)

                g_missing = self.epic_cli("create", "--project", epic_proj, "--brief", "Restart without project profile")["id"]
                k_missing = str(uuid.uuid4())
                rec_missing = self.epic_cli(
                    "research", "--project", epic_proj, "--goal", g_missing,
                    "--expected-version", "0", "--request-id", k_missing,
                )
                assert rec_missing["state"] == "queued", rec_missing

            self.config = missing_proj_cfg
            with self.daemon():
                v_missing = self.epic_cli("show", "--project", epic_proj, "--goal", g_missing)
                assert v_missing["research"]["state"] == "failed" and v_missing["research"]["reason_code"] == "coordinator_profile_not_configured", v_missing["research"]
                replay_missing = self.epic_cli(
                    "research", "--project", epic_proj, "--goal", g_missing,
                    "--expected-version", "0", "--request-id", k_missing,
                )
                assert replay_missing == rec_missing, (replay_missing, rec_missing)

            # Restore project profile: explicit retry with a NEW key succeeds, failure after claim allows manual propose
            # without leaking raw adapter output, and an independent request finishes cleanly.
            self.config = epic_cfg
            with self.daemon():
                k_retry = str(uuid.uuid4())
                att_retry = self.epic_cli(
                    "research", "--project", epic_proj, "--goal", g_no_acp,
                    "--expected-version", "0", "--request-id", k_retry,
                )
                assert att_retry["attempt_id"] != rec_no_acp["attempt_id"], att_retry
                v_retry = self._wait_epic(
                    lambda: (lambda v: v if v.get("research") and v["research"]["state"] == "proposed" and v["goal"]["current_version"] == 1 else None)(
                        self.epic_cli("show", "--project", epic_proj, "--goal", g_no_acp)
                    ),
                    timeout=30,
                )
                assert v_retry["research"]["attempt_id"] == att_retry["attempt_id"], v_retry["research"]

                # Failure after claim (malformed adapter JSON in native mode) -> failed without secret leak,
                # manual propose succeeds, and an independent ordinary request completes.
                g_fail = self.epic_cli("create", "--project", epic_proj, "--brief", "FAIL_AFTER_CLAIM_BAD_JSON: bad reply")["id"]
                self.epic_cli("research", "--project", epic_proj, "--goal", g_fail, "--expected-version", "0")
                v_fail = self._wait_epic(
                    lambda: (lambda v: v if v.get("research") and v["research"]["state"] == "failed" else None)(
                        self.epic_cli("show", "--project", epic_proj, "--goal", g_fail)
                    ),
                    timeout=30,
                )
                assert v_fail["research"]["reason_code"] == "research_proposal_invalid", v_fail["research"]
                assert "RAW_ADAPTER_SECRET_SHOULD_NOT_LEAK" not in json.dumps(v_fail), v_fail

                manual_file = self.root / "manual-after-fail.json"
                manual_file.write_text(json.dumps({
                    "expected_version": 0,
                    "goal": "Manual fallback after failed research",
                    "boundaries": ["Local only"],
                    "criteria": [{"id": "manual-ok", "description": "Manual criterion", "check": "Verified manually", "required": True}],
                    "delivery_scope": [{"key": "manual-step", "title": "Manual step", "criteria_ids": ["manual-ok"]}],
                }), encoding="utf-8")
                manual_v1 = self.epic_cli("propose", "--project", epic_proj, "--goal", g_fail, "--file", str(manual_file))
                assert manual_v1["version"] == 1 and manual_v1["created_by"] == "owner", manual_v1

                indep = self.cli("create", "--project", epic_proj, "--goal", "Independent request after research failure")["id"]
                indep_res = self.wait(indep, lambda: self.cli("result", "--request", indep)["result"], timeout=30)
                assert indep_res is not None and indep_res["revision"], indep_res

            # 3) Negative adapter response (adapter does not confirm sandbox_option): fails before prompt,
            #    leaves no version, never prompts, and manual propose remains available.
            self.config = refuse_cfg
            with self.daemon():
                g_refuse = self.epic_cli("create", "--project", epic_proj, "--brief", "Adapter refuses sandbox option")["id"]
                self.epic_cli("research", "--project", epic_proj, "--goal", g_refuse, "--expected-version", "0")
                v_refuse = self._wait_epic(
                    lambda: (lambda v: v if v.get("research") and v["research"]["state"] == "failed" else None)(
                        self.epic_cli("show", "--project", epic_proj, "--goal", g_refuse)
                    ),
                    timeout=30,
                )
                assert v_refuse["research"]["reason_code"] == "research_policy_unconfirmed", v_refuse["research"]
                assert v_refuse["goal"]["current_version"] == 0 and v_refuse["versions"] == [], v_refuse
                assert not (epic_res_refuse_home / "unexpected-prompt.marker").exists()
                manual_refuse_v1 = self.epic_cli("propose", "--project", epic_proj, "--goal", g_refuse, "--file", str(manual_file))
                assert manual_refuse_v1["version"] == 1 and manual_refuse_v1["created_by"] == "owner", manual_refuse_v1
                assert self.git_in(epic_repo, "rev-parse", "HEAD").strip() == epic_base
                assert self.git_in(epic_repo, "status", "--porcelain") == ""
            print("Epic research e2e passed (live native sandbox_option v1->feedback->v2, 2 dependent requests with B waiting for A, dropped-response replay across restart, unserviced startup reconciliation, unconfirmed sandbox refusal, post-claim failure + manual propose + independent request)")
        finally:
            self.config = saved_config

    def run(self):
        self.bootstrap()
        with self.daemon() as process:
            self.verify_post_restart_projects_readiness()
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
            self.verify_coordinator_autonomy()
            self.verify_planning_consultation()
            state = self.start_worktree_interleaving()
        with self.daemon():
            loss = self.finish_worktree_interleaving_and_trigger_loss(state)
        with self.daemon():
            self.verify_after_loss_restart(state, loss)
            clean_req, manual_grant = self.verify_revmux_reviews()
        with self.daemon(configured=False):
            self.verify_manual_grants_after_restart(clean_req, manual_grant)
            self.verify_closed_visibility_after_project_upgrade(clean_req)
        self.verify_setup_recovery()
        self.verify_parallel_project_requests()
        self.verify_epic_research_e2e()


if __name__ == "__main__":
    with tempfile.TemporaryDirectory(prefix="artel-acp-e2e-") as directory:
        os.umask(0o077)
        Acceptance(Path(directory).resolve()).run()
    print("ACP CLI acceptance passed (projects register/list/readiness before and after restart, review return, interrupted handoff, addressed owner decision, isolated request worktrees, restart, workspace loss, mandatory revmux review, bounded ACP setup retry recovery, and per-project parallel request scheduling)")
