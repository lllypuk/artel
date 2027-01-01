"""Submit work through the owner CLI to a real daemon and deterministic ACP adapters."""
from contextlib import contextmanager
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

from verified_tls import VerifiedHTTPSConnection, daemon_record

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
    def daemon(self, configured=True, data_dir=None):
        args = [BIN / "arteld", "--listen", "127.0.0.1:0", "--data-dir", data_dir or (self.root / "db"),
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

if "Review flow deps 2-round:" in goal:
    a_content = subprocess.check_output(["git", "-C", workdir, "show", f"{{head_sha}}:a.txt"], text=True)
    if run_name == "01-initial":
        assert profile == "hybrid" and a_content == "v1-fail1\\n", (profile, a_content)
        print(json.dumps({{
            "scope": {{"task": task, "run": run_name}},
            "sources": {{"expected": 2, "reported": 2, "degraded": [], "agents": [{{"name": "reviewer", "degraded": False}}, {{"name": "peer", "degraded": False}}]}},
            "findings": [{{
                "id": "major-r1", "file": "a.txt", "line": 1, "end_line": 1,
                "severity": "major", "confidence": 95, "title": "Round 1 failure",
                "body": "Contains v1-fail1", "fix": "Advance to v2",
                "verdict": "confirmed", "reason": "verified",
                "sources": ["reviewer"], "lenses": ["bugs"]
            }}],
            "open_questions": [],
            "gate_passed": False,
            "gating_count": 1,
        }}))
        sys.exit(1)
    if run_name == "02-after-fix":
        assert profile == "hybrid-final" and a_content == "v2-fail2\\n", (profile, a_content)
        print(json.dumps({{
            "scope": {{"task": task, "run": run_name}},
            "sources": {{"expected": 2, "reported": 2, "degraded": [], "agents": [{{"name": "reviewer", "degraded": False}}, {{"name": "peer", "degraded": False}}]}},
            "findings": [{{
                "id": "major-r2", "file": "a.txt", "line": 1, "end_line": 1,
                "severity": "major", "confidence": 95, "title": "Round 2 failure",
                "body": "Contains v2-fail2", "fix": "Advance to v3-pass",
                "verdict": "confirmed", "reason": "verified",
                "sources": ["reviewer"], "lenses": ["bugs"]
            }}],
            "open_questions": [],
            "gate_passed": False,
            "gating_count": 1,
        }}))
        sys.exit(1)
    assert profile == "hybrid-final" and a_content == "v3-pass\\n", (profile, run_name, a_content)
    print(json.dumps({{
        "scope": {{"task": task, "run": run_name}},
        "sources": {{"expected": 2, "reported": 2, "degraded": [], "agents": [{{"name": "reviewer", "degraded": False}}, {{"name": "peer", "degraded": False}}]}},
        "findings": [],
        "open_questions": [],
        "gate_passed": True,
        "gating_count": 0,
    }}))
    sys.exit(0)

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

if "Artel facade E2E:" in goal:
    feat = subprocess.check_output(["git", "-C", workdir, "show", f"{{head_sha}}:feature.txt"], text=True)
    if run_name == "01-initial":
        assert profile == "hybrid" and feat == "v2\\n", (profile, feat)
        print(json.dumps({{
            "scope": {{"task": task, "run": run_name}},
            "sources": {{"expected": 2, "reported": 2, "degraded": [], "agents": [{{"name": "reviewer", "degraded": False}}, {{"name": "peer", "degraded": False}}]}},
            "findings": [{{
                "id": "major-facade-1", "file": "feature.txt", "line": 1, "end_line": 1,
                "severity": "major", "confidence": 95, "title": "Need v3",
                "body": "feature.txt is still v2", "fix": "Update feature.txt to v3",
                "verdict": "confirmed", "reason": "verified",
                "sources": ["reviewer"], "lenses": ["bugs"]
            }}],
            "open_questions": [],
            "gate_passed": False,
            "gating_count": 1,
        }}))
        sys.exit(1)
    assert profile == "hybrid-final" and run_name == "02-after-fix" and feat == "v3\\n", (profile, run_name, feat)
    print(json.dumps({{
        "scope": {{"task": task, "run": run_name}},
        "sources": {{"expected": 2, "reported": 2, "degraded": [], "agents": [{{"name": "reviewer", "degraded": False}}, {{"name": "peer", "degraded": False}}]}},
        "findings": [],
        "open_questions": [],
        "gate_passed": True,
        "gating_count": 0,
    }}))
    sys.exit(0)

if "Follow-up polish" in goal:
    polish = subprocess.check_output(["git", "-C", workdir, "show", f"{{head_sha}}:polish.txt"], text=True)
    assert profile == "hybrid" and polish == "polished\\n", (profile, polish)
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
            "path_dirs": [str(Path(os.path.realpath(sys.executable)).parent)],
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
        # Legacy review_flow_v1 E2E suite pins protocol explicitly after task_result_v1 became default.
        if command == "create" and "--protocol" not in args and "--execution-mode" not in args:
            args = (*args, "--protocol", "review_flow_v1")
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
        assert [(t["from"], t["to"], t["author"], t.get("action")) for t in history] == [
            ("planned", "development", developer, "start"),
            ("development", "review", developer, "submit"),
            ("review", "review", "coordinator", "rework"),
            ("review", "review", developer, "resubmit"),
            ("review", "review", "coordinator", "accept"),
            ("review", "done", "coordinator", "close_done"),
        ], history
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
        assert result["cards"] == [{"card_id": developer, "version": card["version"] - 1, "revision": fixed}]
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
        assert [(t["from"], t["to"], t["author"], t.get("action")) for t in direct_hist] == [
            ("planned", "development", direct_card["id"], "start"),
            ("development", "review", direct_card["id"], "submit"),
            ("review", "review", "coordinator", "accept"),
            ("review", "done", "coordinator", "close_done"),
        ], direct_hist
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
        assert [(t["from"], t["to"], t["author"], t.get("action")) for t in hist] == [
            ("planned", "planned", "coordinator", "approve_consultation"),
            ("planned", "development", card["id"], "start"),
            ("development", "review", card["id"], "submit"),
            ("review", "review", "coordinator", "accept"),
            ("review", "done", "coordinator", "close_done"),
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
        card_b = next(c for c in self.items("cards", rework_req) if c["title"] == "Card B")
        transitions_a = self.items("transitions", rework_req, "--card", card_a["id"])
        assert any(
            tr["from"] == "review" and tr["to"] == "review" and tr.get("action") == "rework" and tr["author"] == "coordinator"
            for tr in transitions_a
        ), transitions_a
        transitions_b = self.items("transitions", rework_req, "--card", card_b["id"])
        assert any(tr.get("action") == "dependency_invalidated" for tr in transitions_b), transitions_b
        stats_a = self.stats("task", "--request", rework_req, "--card", card_a["id"])["quality"]
        stats_b = self.stats("task", "--request", rework_req, "--card", card_b["id"])["quality"]
        assert stats_a["rework_returns"] == 1 and stats_a["review_returns"] == 1 and stats_a["review_submissions"] == 2, stats_a
        assert stats_b["rework_returns"] == 0 and stats_b["review_returns"] == 0 and stats_b["review_submissions"] == 1, stats_b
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
        assert d1["diagnostic"]["category"] == "incomplete_roster" and d1["diagnostic"]["stage"] == "find", d1["diagnostic"]
        assert d1["diagnostic"]["reason_code"] == "degraded_sources" and d1["diagnostic"]["next_step"] == "retry_review", d1["diagnostic"]
        assert d2["state"] == "passed" and d2["retry_of"] == d1["id"] and d2["head_revision"] == deg_res["revision"]
        deg_notices = [m for m in self.items("channel", deg_req) if m["author"] == "arteld" and m["recipient"] == "owner"]
        assert len(deg_notices) == 1 and "incomplete roster" in deg_notices[0]["text"] and "degraded: peer" in deg_notices[0]["text"], deg_notices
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

    def verify_setup_recovery(self, part="all"):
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

            if part not in ("all", "retry", "exhaust", "timeouts_a", "timeouts_b"):
                raise ValueError(f"unknown setup_recovery part: {part!r}")
            run_transient = part in ("all", "retry")
            run_exhaust = part in ("all", "exhaust")
            run_perm = part in ("all", "retry")
            run_to_a = part in ("all", "timeouts_a")
            run_to_b = part in ("all", "timeouts_b")

            req_exhaust = None
            ex_wt = None
            if run_transient or run_exhaust:
                with self.daemon() as proc1:
                    if run_transient:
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

                    if run_exhaust:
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

            req_to = to_inv = to_ch = None
            req_dev_to = dev_id = dev_wt = dev_inv = dev_ch = dev_rel = None
            req_interim = interim_inv = interim_ch = None

            with self.daemon() as proc2:
                if run_exhaust:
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

                if run_perm:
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

                if run_to_a:
                    # 5) Post-prompt timeout (coordinator before card creation) -> immediate block with 0 retries and no duplicate prompt.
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

                if run_to_b:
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

                if run_to_a:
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

                if run_to_b:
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

            if run_to_a or run_to_b:
                with self.daemon():
                    # 9) After daemon restart: peer work proceeds normally, while prior running-timeout blocks never resume or duplicate,
                    #    and the developer's uncommitted worktree edit remains intact.
                    req_peer_after = create_recovery_request(
                        "peer_after_timeout",
                        "Recovery peer after timeout restart: scheduler skips existing blocks",
                    )
                    self.wait(req_peer_after, lambda: self.cli("result", "--request", req_peer_after)["result"], timeout=20)
                    self.wait_idle(req_peer_after)

                    if run_to_b:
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

                    if run_to_a:
                        assert self.invocations(req_to) == to_inv
                        assert len(work_blocked_events(req_to)) == 1
                        assert self.items("channel", req_to) == to_ch

                        assert self.invocations(req_interim) == interim_inv
                        assert len(work_blocked_events(req_interim)) == 1
                        assert self.items("channel", req_interim) == interim_ch
        finally:
            self.config = saved_config

    def verify_handoff_recovery(self):
        handoff_repo = self.root / "handoff-repo"
        handoff_repo.mkdir(mode=0o700)
        self.git_in(handoff_repo, "init", "-q")
        (handoff_repo / "README.txt").write_text("base\n", encoding="utf-8")
        self.git_in(handoff_repo, "add", "README.txt")
        self.git_in(handoff_repo, "-c", "user.name=Owner", "-c", "user.email=owner@example.invalid", "commit", "-qm", "base")
        handoff_base = self.git_in(handoff_repo, "rev-parse", "HEAD").strip()

        with self.daemon(configured=False):
            handoff_proj = self.projects_cli("register", "--name", "Handoff ACP pilot", "--root", str(handoff_repo))["id"]

        handoff_config = self.root / "private/acp-handoff.json"
        scenario_path = self.root / "handoff-scenario.json"
        handoff_cmd = [sys.executable, "-B", str(AGENT), "handoff-e2e", str(self.invocation_log), str(scenario_path)]
        profiles = {
            role: {"command": handoff_cmd, "home": str(self.root / role), "model": model}
            for role, model in (("coordinator", "gpt-6.2-astra"), ("developer", "gemini-pro-orchestrator-neon"))
        }
        profiles["coordinator"]["level"] = {"id": "reasoning_effort", "value": "high"}
        handoff_config.write_text(json.dumps({
            "artelctl": str(BIN / "artelctl"),
            "turn_timeout_seconds": 60,
            "projects": {handoff_proj: profiles},
        }), encoding="utf-8")
        handoff_config.chmod(0o600)

        saved_config = self.config
        self.config = handoff_config
        try:
            def write_scenario(slug, scenario, **extra):
                directory = self.root / ("handoff-" + slug)
                directory.mkdir(mode=0o700, exist_ok=True)
                payload = {"scenario": scenario, "dir": str(directory), **extra}
                tmp = scenario_path.with_suffix(".tmp")
                tmp.write_text(json.dumps(payload), encoding="utf-8")
                tmp.replace(scenario_path)
                return directory

            def events_for(req_id):
                return self.cli("events", "--request", req_id, "--limit", "100")["events"]

            def work_blocked_events(req_id):
                return [ev for ev in events_for(req_id) if ev["kind"] == "work_blocked"]

            def fact_messages(req_id):
                return [m for m in self.items("channel", req_id)
                        if m["recipient"] == "coordinator" and m["author"] not in ("owner", "coordinator", "arteld")
                        and m["text"].startswith("Server-side handoff recovery:")]

            def owner_acks(req_id):
                return [m for m in self.items("channel", req_id)
                        if m["author"] == "coordinator" and m["recipient"] == "owner"
                        and m["text"] == "Coordinator inspected server handoff fact."]

            def continue_owner(req_id, participant):
                self.cli("message", "--request", req_id, "--recipient", participant,
                         "--text", "Owner manual continuation")

            def assert_saved_grant_rejected(directory, restarted=False):
                grant_path = directory / "saved-developer.grant"
                assert grant_path.exists(), grant_path
                res = subprocess.run(
                    [BIN / "artelctl", "requests", "show", "--endpoint", self.endpoint, "--agent-file", str(grant_path)],
                    env=self.env, capture_output=True, text=True, timeout=10, check=False,
                )
                assert res.stdout == "", (res.stdout, res.stderr)
                if restarted:
                    assert res.returncode == 1 and (
                        "HTTP 401" in res.stderr
                        or "endpoint does not match verified daemon discovery" in res.stderr
                    ), (res.returncode, res.stdout, res.stderr)
                else:
                    assert res.returncode == 1 and "HTTP 401" in res.stderr, (res.returncode, res.stdout, res.stderr)

            def assert_handoff_stats(project_id, expected):
                report = self.stats("project", "--project", project_id, "--json")
                serialized = json.dumps(report)
                rel = report["reliability"]
                assert rel["handoff_fact_messages"] == expected["fact_messages"], rel
                assert rel["completed_turns"] == expected["completed_turns"], rel
                assert rel["confirmed_owner_unblocks"] == expected["confirmed_owner_unblocks"], rel
                want_rate = 100 * rel["confirmed_owner_unblocks"] / rel["completed_turns"] if rel["completed_turns"] else None
                if want_rate is None:
                    assert rel["owner_unblocks_per_100_completed_turns"] is None, rel
                else:
                    assert abs(rel["owner_unblocks_per_100_completed_turns"] - want_rate) < 1e-9, rel
                if expected.get("total_turns") is not None:
                    assert rel["total_turns"] == expected["total_turns"], rel
                if expected.get("usage_turns") is not None:
                    assert report["usage"]["acp_turns"] == expected["usage_turns"], report["usage"]
                for private in ("Server-side handoff recovery", "saved-developer.grant", "handoff-"):
                    assert private not in serialized, f"project stats leaked {private}: {serialized}"
                return report

            with self.daemon() as proc1:
                # 1) Successful fact in a fresh coordinator session, verified without a repeated external action.
                success_dir = write_scenario("success", "success", fresh_coordinator_session=True)
                req_ok = self.cli("create", "--project", handoff_proj, "--goal", "Handoff recovery success")["id"]
                self.wait(req_ok, lambda: len(owner_acks(req_ok)) == 1, timeout=30)
                self.wait(req_ok, lambda: self.stats("request", "--request", req_ok)["reliability"]["total_turns"] == 3, timeout=20)
                self.wait_idle(req_ok)
                fact, = fact_messages(req_ok)
                card, = self.items("cards", req_ok)
                assert fact["author"] == card["id"] and card["state"] == "development", (fact, card)
                for expected in ("Server-side handoff recovery", "development", "Inspect existing"):
                    assert expected in fact["text"], fact
                for forbidden in ("tests passed", "fake-fact", "injected-marker", "touch ", "ready for review", "accepted"):
                    assert forbidden not in fact["text"].lower(), (forbidden, fact)
                assert not (success_dir / "injected-marker").exists()
                assert (success_dir / "side-effects").read_text(encoding="utf-8").splitlines() == ["developer-turn"]
                logged = [json.loads(line) for line in (success_dir / "turns").read_text(encoding="utf-8").splitlines() if line]
                assert [role for role, _ in logged] == ["coordinator", card["id"], "coordinator"], logged
                coord_sessions = [session for role, session in logged if role == "coordinator"]
                assert len(set(coord_sessions)) == 2, coord_sessions
                assert work_blocked_events(req_ok) == []
                assert len(owner_acks(req_ok)) == 1
                assert len(self.items("channel", req_ok)) == 2
                success_stats = assert_handoff_stats(handoff_proj, {
                    "fact_messages": 1, "completed_turns": 3, "confirmed_owner_unblocks": 0,
                    "total_turns": 3, "usage_turns": 3,
                })
                for session in coord_sessions:
                    assert session not in json.dumps(success_stats)
                assert_saved_grant_rejected(success_dir)
                assert self.git_in(handoff_repo, "rev-parse", "HEAD").strip() == handoff_base
                assert self.git_in(handoff_repo, "status", "--porcelain") == ""

                # 2) Daemon crash with a durable claim before the finish write: no fact and no inferred end_turn.
                before_dir = write_scenario("before-write", "daemon_stop_before_write")
                req_before = self.cli("create", "--project", handoff_proj, "--goal", "Handoff recovery crash before write")["id"]
                self.wait(req_before, lambda: (before_dir / "ready").exists(), timeout=20)
                proc1.kill()
                proc1.wait(timeout=5)

            with self.daemon() as proc2:
                self.wait(req_before, lambda: len(self.stats("request", "--request", req_before)["live"]["blocked"]) == 1, timeout=20)
                before_card, = self.items("cards", req_before)
                assert before_card["state"] == "development"
                assert fact_messages(req_before) == []
                assert len(work_blocked_events(req_before)) == 1
                before_channel = self.items("channel", req_before)
                assert len(before_channel) == 1 and before_channel[0]["author"] == "arteld" and before_channel[0]["recipient"] == "owner", before_channel
                before_rel = self.stats("request", "--request", req_before)["reliability"]
                assert before_rel["handoff_fact_messages"] == 0 and before_rel["blocked_turns"] == 1, before_rel
                before_invocations = self.invocations(req_before)
                assert len([i for i in before_invocations if i["role"] == before_card["id"] and i["event"] == "prompt"]) == 1
                continue_owner(req_before, before_card["id"])
                self.wait(req_before, lambda: any(m["recipient"] == "owner" and m["text"] == "Manual continuation acknowledged."
                                                   for m in self.items("channel", req_before)), timeout=20)
                self.wait(req_before, lambda: self.stats("request", "--request", req_before)["reliability"]["total_turns"] == 3, timeout=20)
                self.wait_idle(req_before)
                assert fact_messages(req_before) == []
                assert len(work_blocked_events(req_before)) == 1
                assert len(self.items("channel", req_before)) == len(before_channel) + 2
                after_invocations = self.invocations(req_before)
                assert len([i for i in after_invocations if i["role"] == before_card["id"] and i["event"] == "prompt"]) == 2
                assert_handoff_stats(handoff_proj, {
                    "fact_messages": 1, "completed_turns": 5, "confirmed_owner_unblocks": 1,
                    "total_turns": 6, "usage_turns": 6,
                })

                # 3) Daemon crash after the committed fact: restart keeps exactly one fact and blocks the interrupted coordinator.
                after_dir = write_scenario("after-write", "stop_after_write")
                req_after = self.cli("create", "--project", handoff_proj, "--goal", "Handoff recovery crash after write")["id"]
                self.wait(req_after, lambda: (after_dir / "coordinator-fact-ready").exists(), timeout=30)
                assert len(fact_messages(req_after)) == 1
                proc2.kill()
                proc2.wait(timeout=5)

            with self.daemon() as proc3:
                self.wait(req_after, lambda: len(self.stats("request", "--request", req_after)["live"]["blocked"]) == 1, timeout=20)
                blocked, = self.stats("request", "--request", req_after)["live"]["blocked"]
                assert blocked["participant"] == "coordinator", blocked
                assert len(fact_messages(req_after)) == 1
                assert len(work_blocked_events(req_after)) == 1
                after_card, = self.items("cards", req_after)
                assert after_card["state"] == "development"
                assert (after_dir / "side-effects").read_text(encoding="utf-8").splitlines() == ["developer-turn"]
                assert not (after_dir / "injected-marker").exists()
                assert_saved_grant_rejected(after_dir, restarted=True)
                crash_rel = self.stats("request", "--request", req_after)["reliability"]
                assert crash_rel["total_turns"] == 3 and crash_rel["handoff_fact_messages"] == 1, crash_rel
                continue_owner(req_after, "coordinator")
                self.wait(req_after, lambda: len(owner_acks(req_after)) == 1, timeout=20)
                self.wait(req_after, lambda: self.stats("request", "--request", req_after)["reliability"]["total_turns"] == 4, timeout=20)
                self.wait_idle(req_after)
                assert len(fact_messages(req_after)) == 1
                assert len(owner_acks(req_after)) == 1
                assert (after_dir / "side-effects").read_text(encoding="utf-8").splitlines() == ["developer-turn"]
                after_inv = self.invocations(req_after)
                assert len([i for i in after_inv if i["role"] == after_card["id"] and i["event"] == "prompt"]) == 1
                assert_handoff_stats(handoff_proj, {
                    "fact_messages": 2, "completed_turns": 8, "confirmed_owner_unblocks": 2,
                    "total_turns": 10, "usage_turns": 10,
                })
                # Re-read the event stream as replay: repeated reads and a restart must not duplicate messages, facts or turns.
                replay_events = events_for(req_after)
                assert replay_events == events_for(req_after)
                replay_channel = self.items("channel", req_after)
                proc3.kill()
                proc3.wait(timeout=5)

            with self.daemon():
                assert events_for(req_after) == replay_events
                assert self.items("channel", req_after) == replay_channel
                assert len(fact_messages(req_after)) == 1
                assert len(owner_acks(req_after)) == 1
                assert self.invocations(req_after) == after_inv
                assert self.stats("request", "--request", req_after)["reliability"]["total_turns"] == 4
                assert self.git_in(handoff_repo, "rev-parse", "HEAD").strip() == handoff_base
                assert self.git_in(handoff_repo, "status", "--porcelain") == ""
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
            "path_dirs": [str(Path(os.path.realpath(sys.executable)).parent)],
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

    def start_review_flow_deps_two_rounds_until_restart(self):
        req_id = self.cli(
            "create", "--project", self.review_project,
            "--goal", "Review flow deps 2-round: A->B with two failing rounds, restart, and pass",
        )["id"]
        ws = self.wait(req_id, lambda: (lambda w: w if w and w["state"] == "ready" else None)(self.cli("show", "--request", req_id)["workspace"]), timeout=30)
        marker = Path(ws["path"]) / "rf-round2-submitted"
        self.wait(req_id, marker.exists, timeout=45)
        submitted_sha = marker.read_text(encoding="utf-8").strip()
        cards = self.items("cards", req_id)
        card_a = next(c for c in cards if c["title"] == "Card A")
        card_b = next(c for c in cards if c["title"] == "Card B")
        assert card_a["state"] == "review" and card_a.get("review_status") == "pending_review" and card_a.get("review_round") == 2, card_a
        assert card_a["revision"] == submitted_sha, (card_a, submitted_sha)
        assert card_b["state"] == "review" and card_b.get("review_status") == "reverify_required", card_b
        pre_events = self.cli("events", "--request", req_id, "--limit", "100")["events"]
        assert not any(ev["kind"] == "card_done" for ev in pre_events), pre_events
        return req_id, submitted_sha

    def verify_review_flow_deps_two_rounds_after_restart(self, req_id, round2_sha):
        res = self.wait(req_id, lambda: self.cli("result", "--request", req_id)["result"], timeout=45)
        self.wait_idle(req_id)
        reviews = self.items("reviews", req_id)
        assert len(reviews) == 3, reviews
        assert [r["state"] for r in reviews] == ["failed", "failed", "passed"], reviews
        assert [r["profile"] for r in reviews] == ["hybrid", "hybrid-final", "hybrid-final"], reviews
        assert reviews[1]["head_revision"] == round2_sha and reviews[2]["head_revision"] == res["revision"], (reviews, res)

        cards = self.items("cards", req_id)
        card_a = next(c for c in cards if c["title"] == "Card A")
        card_b = next(c for c in cards if c["title"] == "Card B")
        assert card_a["state"] == "done" and card_b["state"] == "done", cards
        assert sorted(res["cards"], key=lambda x: x["card_id"]) == sorted(
            [
                {"card_id": card_a["id"], "version": card_a["version"] - 1, "revision": card_a["revision"]},
                {"card_id": card_b["id"], "version": card_b["version"] - 1, "revision": card_b["revision"]},
            ],
            key=lambda x: x["card_id"],
        ), (res["cards"], cards)

        tr_a = self.items("transitions", req_id, "--card", card_a["id"])
        assert [t.get("action") for t in tr_a] == [
            "start", "submit", "accept",
            "rework", "resubmit", "accept",
            "rework", "resubmit", "accept",
            "close_done",
        ], tr_a
        tr_b = self.items("transitions", req_id, "--card", card_b["id"])
        assert [t.get("action") for t in tr_b] == [
            "start", "submit", "accept",
            "dependency_invalidated", "accept",
            "dependency_invalidated", "accept",
            "close_done",
        ], tr_b

        qa = self.stats("task", "--request", req_id, "--card", card_a["id"])["quality"]
        qb = self.stats("task", "--request", req_id, "--card", card_b["id"])["quality"]
        assert qa["review_submissions"] == 3 and qa["review_returns"] == 2 and qa["rework_returns"] == 2 and qa["first_pass_accepted"] is False, qa
        assert qb["review_submissions"] == 1 and qb["review_returns"] == 0 and qb["rework_returns"] == 0 and qb["first_pass_accepted"] is True, qb

        events = self.cli("events", "--request", req_id, "--limit", "100")["events"]
        assert [ev["kind"] for ev in events] == ["card_done", "card_done", "request_completed"], events

    def run_core(self):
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

    def run_autonomy(self):
        self.bootstrap()
        with self.daemon():
            self.owner_questions()
            self.verify_coordinator_autonomy()
            self.verify_planning_consultation()

    def run_worktrees(self):
        self.bootstrap()
        with self.daemon():
            state = self.start_worktree_interleaving()
        with self.daemon():
            loss = self.finish_worktree_interleaving_and_trigger_loss(state)
        with self.daemon():
            self.verify_after_loss_restart(state, loss)

    def run_revmux(self):
        self.bootstrap()
        with self.daemon() as process:
            # Create one closed coordinator-mode request before verify_revmux_reviews()
            # so verify_closed_visibility_after_project_upgrade checks review_required=false retention.
            self.verify(self.submit("Write a local label"), "orchard")
            clean_req, manual_grant = self.verify_revmux_reviews()
            rf_req, rf_round2_sha = self.start_review_flow_deps_two_rounds_until_restart()
            process.kill()
            process.wait(timeout=5)
        with self.daemon():
            self.verify_review_flow_deps_two_rounds_after_restart(rf_req, rf_round2_sha)
        with self.daemon(configured=False):
            self.verify_manual_grants_after_restart(clean_req, manual_grant)
            self.verify_closed_visibility_after_project_upgrade(clean_req)

    def run_setup_recovery(self, part="all"):
        self.verify_setup_recovery(part=part)

    def run_handoff_recovery(self):
        self.verify_handoff_recovery()

    def write_fake_direct_developer(self):
        script_path = self.root / "bin/fake-direct-dev"
        script = f"""#!{sys.executable}
import json, os, subprocess, sys, uuid
from pathlib import Path

role = os.environ["ARTEL_ACP_PARTICIPANT"]
model = "gemini-pro-orchestrator-neon"
model_value = "other"
session_id = ""

def send(data):
    print(json.dumps({{"jsonrpc": "2.0", **data}}), flush=True)

def options():
    return [{{
        "id": "model",
        "type": "select",
        "currentValue": model_value,
        "options": [{{
            "group": "models",
            "name": "Models",
            "options": [{{"value": model, "name": model}}, {{"value": "other", "name": "Other"}}],
        }}],
    }}]

def cli(command, *args):
    return json.loads(subprocess.check_output(
        [os.environ["ARTEL_ACP_CLI"], "requests", command, "--endpoint",
         os.environ["ARTEL_ACP_ENDPOINT"], *args], text=True, timeout=15))

for raw in sys.stdin:
    raw = raw.strip()
    if not raw:
        continue
    call = json.loads(raw)
    method = call["method"]
    params = call.get("params") or {{}}
    if method == "initialize":
        send({{"id": call["id"], "result": {{
            "protocolVersion": 1,
            "agentCapabilities": {{"loadSession": True}},
            "agentInfo": {{"name": "fake-direct-dev", "version": "1.0.0"}},
        }}}})
    elif method in ("session/new", "session/load"):
        session_id = params["sessionId"] if method == "session/load" else f"{{role}}-{{uuid.uuid4()}}"
        res = {{"configOptions": options()}}
        if method == "session/new":
            res["sessionId"] = session_id
        send({{"id": call["id"], "result": res}})
    elif method == "session/set_config_option":
        if params.get("configId") == "model":
            model_value = params["value"]
        send({{"id": call["id"], "result": {{"configOptions": options()}}}})
    elif method == "session/prompt":
        req = cli("show")
        card = cli("card", "--card", role)
        if card["state"] == "planned":
            moved = cli("move", "--card", role, "--state", "development",
                        "--expected-version", str(card["version"]))
            if "Follow-up polish" in req["goal"]:
                Path("polish.txt").write_text("polished\\n", encoding="utf-8")
                cli("submit-candidate", "--card", role,
                    "--expected-version", str(moved["version"]),
                    "--summary", "Follow-up polish")
            else:
                Path("feature.txt").write_text("v1\\n", encoding="utf-8")
                cli("submit-candidate", "--card", role,
                    "--expected-version", str(moved["version"]),
                    "--summary", "Initial v1 candidate")
        elif card["state"] == "review" and card.get("review_status") == "rework_requested":
            cur = Path("feature.txt").read_text(encoding="utf-8")
            if cur == "v1\\n":
                Path("feature.txt").write_text("v2\\n", encoding="utf-8")
                cli("submit-candidate", "--card", role,
                    "--expected-version", str(card["version"]),
                    "--summary", "Fixed candidate_check v2")
            elif cur == "v2\\n":
                Path("feature.txt").write_text("v3\\n", encoding="utf-8")
                cli("submit-candidate", "--card", role,
                    "--expected-version", str(card["version"]),
                    "--summary", "Fixed revmux v3")
            else:
                raise AssertionError(f"unexpected feature.txt during rework: {{cur!r}}")
        else:
            raise AssertionError(f"unexpected direct card state: {{card}}")
        send({{"id": call["id"], "result": {{"stopReason": "end_turn"}}}})
    else:
        raise ValueError(method)
"""
        script_path.write_text(script, encoding="utf-8")
        script_path.chmod(0o700)
        return script_path

    def write_fake_delivery_check(self):
        script_path = self.root / "bin/fake-delivery-check"
        script = (
            "#!/bin/sh\n"
            "if [ -f feature.txt ] && [ \"$(cat feature.txt)\" = \"v1\" ]; then\n"
            "  printf '{\"version\":1,\"failed_cases\":[{\"name\":\"TestFeature\",\"message\":\"expected v2 or later\"}]}\\n' > \"$ARTEL_CHECK_REPORT_FILE\"\n"
            "  exit 1\n"
            "fi\n"
            "exit 0\n"
        )
        script_path.write_text(script, encoding="utf-8")
        script_path.chmod(0o700)
        return script_path

    def verify_artel_facade(self):
        facade_repo = self.root / "facade-repo"
        facade_repo.mkdir(mode=0o700)
        self.git_in(facade_repo, "init", "-q")
        (facade_repo / "README.txt").write_text("base\n", encoding="utf-8")
        self.git_in(facade_repo, "add", "README.txt")
        self.git_in(facade_repo, "-c", "user.name=Owner", "-c", "user.email=owner@example.invalid",
                    "commit", "-qm", "base")
        facade_base_head = self.git_in(facade_repo, "rev-parse", "HEAD").strip()

        fake_revmux = self.write_fake_revmux()
        fake_dev = self.write_fake_direct_developer()
        fake_check = self.write_fake_delivery_check()

        facade_config = self.root / "private/acp-facade.json"
        facade_config.write_text(json.dumps({
            "artelctl": str(BIN / "artelctl"),
            "turn_timeout_seconds": 30,
            "profiles": {
                "dev-only": {
                    "command": [str(fake_dev)],
                    "home": str(self.root / "developer"),
                    "model": "gemini-pro-orchestrator-neon",
                },
            },
            "review_profiles": {
                "revmux-default": {
                    "binary": str(fake_revmux),
                    "config_dir": str(self.root / "revmux-config"),
                    "home": str(self.root / "revmux-home"),
                    "path_dirs": [str(Path(os.path.realpath(sys.executable)).parent)],
                    "timeout_seconds": 30,
                    "initial_profile": "hybrid",
                    "confirm_profile": "hybrid-final",
                    "max_rounds": 3,
                },
            },
            "delivery_check_profiles": {
                "go-checks": {
                    "default": "unit",
                    "timeout_seconds": 30,
                    "checks": {
                        "unit": {
                            "command": [str(fake_check)],
                        },
                    },
                },
            },
        }), encoding="utf-8")
        facade_config.chmod(0o600)

        def artel_cli(*args, stdin_text=None, expected_code=0, cwd=None):
            res = subprocess.run(
                [BIN / "artel", *args],
                cwd=cwd or facade_repo,
                env=self.env,
                input=stdin_text,
                text=True,
                capture_output=True,
                timeout=30,
                check=False,
            )
            assert res.returncode == expected_code, (args, res.returncode, res.stdout, res.stderr)
            return res

        def tech_ops_list(req_id):
            raw = subprocess.check_output(
                [BIN / "artelctl", "requests", "tech-ops", "list",
                 "--endpoint", self.endpoint, "--token-file", str(self.token),
                 "--request", req_id],
                env=self.env, text=True, timeout=15,
            )
            return json.loads(raw)["items"]

        saved_config = self.config
        self.config = facade_config
        try:
            with self.daemon(configured=True, data_dir=self.root / "facade-db"):
                # 1. New repo -> artel run auto-attaches with mandatory review_mode=revmux + explicit --delivery-checks.
                run_res = artel_cli(
                    "run",
                    "--root", str(facade_repo),
                    "--delivery-checks", "go-checks",
                    "--endpoint", self.endpoint,
                    "--token-file", str(self.token),
                    "Artel facade E2E: implement feature",
                    stdin_text="y\nn\n",
                )
                assert "Режим ревью: revmux (профиль revmux-default, обязательное)" in run_res.stdout, run_res.stdout
                assert "Проверки кандидата: go-checks" in run_res.stdout, run_res.stdout
                assert "#1" in run_res.stdout, run_res.stdout

                projs = self.projects_cli("list", "--root", str(facade_repo))["items"]
                assert len(projs) == 1, projs
                proj_id = projs[0]["id"]
                assert projs[0]["review_mode"] == "revmux" and projs[0]["version"] == 1, projs[0]

                readiness = self.projects_cli("readiness", "--project", proj_id)
                assert readiness["ready"] is True, readiness
                assert readiness["configured"]["binding_version"] == 1, readiness["configured"]
                assert readiness["configured"]["review_required_for_new_requests"] is True, readiness["configured"]
                assert readiness["configured"]["revmux_configured"] is True, readiness["configured"]

                reqs = self.cli("list", "--project", proj_id)["items"]
                assert len(reqs) == 1 and reqs[0]["short_id"] == 1, reqs
                req1_id = reqs[0]["id"]

                # 2. Full direct closed loop: candidate_check fail -> auto-rework -> pass ->
                #    revmux round 1 fail (done impossible before revmux pass) -> auto-rework ->
                #    candidate_check pass -> revmux round 2 pass -> done.
                self.wait(req1_id, lambda: self.cli("show", "--request", req1_id)["state"] == "done", timeout=45)
                req1 = self.cli("show", "--request", req1_id)
                assert req1["state"] == "done", req1
                assert req1["short_id"] == 1, req1
                assert req1["execution_mode"] == "direct", req1
                assert req1["review_required"] is True, req1
                # candidate_check + revmux pass must NOT falsely promote delivery_stage to "verified"
                # when no explicit pre-close acceptance_checks were configured.
                assert req1["delivery_stage"] == "local", req1
                rev1 = req1["result"]["revision"]
                assert re.fullmatch(r"[0-9a-f]{40}", rev1), req1["result"]
                assert self.items("decisions", req1_id) == [], "expected 0 owner questions in direct verification loop"

                ops = tech_ops_list(req1_id)
                check_ops = [op for op in ops if op["kind"] == "candidate_check"]
                assert [op["status"] for op in check_ops] == ["failed", "passed", "passed"], check_ops
                assert "TestFeature" in (check_ops[0].get("summary") or "") or any(
                    "TestFeature" in json.dumps(fc) for fc in (check_ops[0].get("failed_cases") or [])
                ), check_ops[0]

                rev_calls = self.revmux_calls(req1_id)
                assert [c["profile"] for c in rev_calls] == ["hybrid", "hybrid-final"], rev_calls
                assert [c["run"] for c in rev_calls] == ["01-initial", "02-after-fix"], rev_calls
                assert rev_calls[-1]["head"] == rev1, (rev_calls, rev1)

                assert self.git_in(facade_repo, "rev-parse", "HEAD").strip() == facade_base_head
                assert self.git_in(facade_repo, "status", "--porcelain") == ""

                # 3. Real artel status, diff, strictly read-only accept, and rework follow-up.
                st_res = artel_cli(
                    "status", "--root", str(facade_repo),
                    "--endpoint", self.endpoint, "--token-file", str(self.token),
                )
                assert "#1" in st_res.stdout and "Artel facade E2E" in st_res.stdout, st_res.stdout

                diff_res = artel_cli(
                    "diff", "1",
                    "--endpoint", self.endpoint, "--token-file", str(self.token),
                )
                assert "feature.txt" in diff_res.stdout and "+v3" in diff_res.stdout, diff_res.stdout

                acc_res = artel_cli(
                    "accept", "1", "--root", str(facade_repo),
                    "--endpoint", self.endpoint, "--token-file", str(self.token),
                )
                assert f"merge --ff-only {rev1}" in acc_res.stdout, acc_res.stdout
                assert self.git_in(facade_repo, "rev-parse", "HEAD").strip() == facade_base_head
                assert self.git_in(facade_repo, "status", "--porcelain") == ""

                rw_res = artel_cli(
                    "rework", "1", "Follow-up polish",
                    "--endpoint", self.endpoint, "--token-file", str(self.token),
                )
                assert "#2" in rw_res.stdout, rw_res.stdout

                reqs_after = self.cli("list", "--project", proj_id)["items"]
                req2_item = next(r for r in reqs_after if r["id"] != req1_id)
                req2_id = req2_item["id"]
                assert req2_item["short_id"] == 2, req2_item

                self.wait(req2_id, lambda: self.cli("show", "--request", req2_id)["state"] == "done", timeout=45)
                req2 = self.cli("show", "--request", req2_id)
                assert req2["state"] == "done" and req2["review_required"] is True, req2
                rev2_calls = self.revmux_calls(req2_id)
                assert len(rev2_calls) == 1 and rev2_calls[0]["profile"] == "hybrid", rev2_calls
                assert rev2_calls[0]["head"] == req2["result"]["revision"], (rev2_calls, req2["result"])

                chain_diff = artel_cli(
                    "diff", "2", "--chain",
                    "--endpoint", self.endpoint, "--token-file", str(self.token),
                )
                assert "feature.txt" in chain_diff.stdout and "+v3" in chain_diff.stdout, chain_diff.stdout
                assert "polish.txt" in chain_diff.stdout and "+polished" in chain_diff.stdout, chain_diff.stdout

                # 4. Live durable binding update without daemon restart once all work is closed.
                upd = self.projects_cli(
                    "update-binding",
                    "--project", proj_id,
                    "--expected-binding-version", "1",
                    "--clear-delivery-checks",
                )
                assert upd["binding"]["version"] == 2, upd
                assert "delivery_checks" not in upd["binding"] or not upd["binding"]["delivery_checks"], upd["binding"]
                assert upd["binding"]["review"]["name"] == "revmux-default", upd["binding"]

                readiness2 = self.projects_cli("readiness", "--project", proj_id)
                assert readiness2["ready"] is True, readiness2
                assert readiness2["configured"]["binding_version"] == 2, readiness2["configured"]
                assert readiness2["configured"]["revmux_configured"] is True, readiness2["configured"]
        finally:
            self.config = saved_config

    def run_artel_facade(self):
        self.verify_artel_facade()

    def run_parallel_requests(self):
        self.write_fake_revmux()
        self.verify_parallel_project_requests()

    def run(self, group="all"):
        if group == "core":
            self.run_core()
        elif group == "autonomy":
            self.run_autonomy()
        elif group == "worktrees":
            self.run_worktrees()
        elif group == "revmux":
            self.run_revmux()
        elif group == "setup_recovery":
            self.run_setup_recovery("all")
        elif group.startswith("setup_recovery_"):
            self.run_setup_recovery(group.removeprefix("setup_recovery_"))
        elif group == "handoff_recovery":
            self.run_handoff_recovery()
        elif group == "parallel_requests":
            self.run_parallel_requests()
        elif group == "artel_facade":
            self.run_artel_facade()
        elif group == "all":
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
            with self.daemon() as process:
                self.verify_after_loss_restart(state, loss)
                clean_req, manual_grant = self.verify_revmux_reviews()
                rf_req, rf_round2_sha = self.start_review_flow_deps_two_rounds_until_restart()
                process.kill()
                process.wait(timeout=5)
            with self.daemon():
                self.verify_review_flow_deps_two_rounds_after_restart(rf_req, rf_round2_sha)
            with self.daemon(configured=False):
                self.verify_manual_grants_after_restart(clean_req, manual_grant)
                self.verify_closed_visibility_after_project_upgrade(clean_req)
            self.verify_setup_recovery()
            self.verify_handoff_recovery()
            self.verify_parallel_project_requests()
            self.verify_artel_facade()
        else:
            raise ValueError(f"unknown group: {group}")


PARALLEL_GROUPS = (
    "revmux",
    "setup_recovery_exhaust",
    "setup_recovery_timeouts_a",
    "setup_recovery_timeouts_b",
    "setup_recovery_retry",
    "handoff_recovery",
    "parallel_requests",
    "artel_facade",
    "worktrees",
    "autonomy",
    "core",
)

VALID_GROUPS = ("all", "setup_recovery", *PARALLEL_GROUPS)


if __name__ == "__main__":
    import argparse
    from parallel_groups import install_child_signal_handlers, run_parallel_groups, validate_private_empty_workdir

    parser = argparse.ArgumentParser(description="Artel ACP CLI end-to-end acceptance suite.")
    parser.add_argument("--group", choices=VALID_GROUPS, default=None, help="Run a single acceptance group.")
    parser.add_argument("--workdir", default=None, help="Pre-created empty private 0700 work directory owned by caller.")
    cli_args = parser.parse_args()

    if cli_args.group is None and os.environ.get("E2E_JOBS", "").strip() != "1":
        if cli_args.workdir is not None:
            parser.error("--workdir requires --group or E2E_JOBS=1")
        run_parallel_groups(
            __file__,
            BIN,
            PARALLEL_GROUPS,
            timeout_s=180.0,
            label="acp_acceptance",
            prefix="artel-acp",
        )
    else:
        install_child_signal_handlers()
        os.umask(0o077)
        if cli_args.workdir:
            Acceptance(validate_private_empty_workdir(cli_args.workdir)).run(cli_args.group or "all")
        else:
            with tempfile.TemporaryDirectory(prefix="artel-acp-e2e-") as directory:
                Acceptance(Path(directory).resolve()).run(cli_args.group or "all")
    print("ACP CLI acceptance passed (projects register/list/readiness before and after restart, review return, interrupted handoff, addressed owner decision, isolated request worktrees, restart, workspace loss, mandatory revmux review, bounded ACP setup retry recovery, and per-project parallel request scheduling)")
