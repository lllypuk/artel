"""Exercise live, completed, missing-usage, and filtered stats via artelctl against an isolated daemon."""
from contextlib import contextmanager
from datetime import datetime, timezone
import json
import os
from pathlib import Path
import re
import select
import shutil
import subprocess
import sys
import tempfile
import time
import uuid

from verified_tls import VerifiedHTTPSConnection

ROOT = Path(__file__).resolve().parents[2]
BIN = Path(os.environ["ARTEL_TEST_BIN_DIR"])
AGENT = ROOT / "internal/acp/testdata/agent.py"


def assert_handoff_reliability(rel):
    assert isinstance(rel["handoff_fact_messages"], int) and rel["handoff_fact_messages"] >= 0, rel
    completed = rel["completed_turns"]
    confirmed = rel["confirmed_owner_unblocks"]
    if completed == 0:
        assert rel["owner_unblocks_per_100_completed_turns"] is None, rel
    else:
        want = 100 * confirmed / completed
        assert abs(rel["owner_unblocks_per_100_completed_turns"] - want) < 1e-9, rel


class StatsAcceptance:
    def __init__(self, root):
        self.root = root
        self.repo = root / "repo"
        self.review_repo = root / "review-repo"
        self.handoff_repo = root / "handoff-repo"
        self.handoff_scenario_path = root / "private/handoff-scenario.json"
        self.handoff_scenario_dir = root / "handoff-scenario"
        self.token = root / "private/owner.token"
        self.config = root / "private/acp.json"
        for name in (
            "repo", "review-repo", "handoff-repo", "private", "owner-home", "coordinator", "developer",
            "handoff-coordinator", "handoff-developer", "tmp", "bin", "revmux-config", "revmux-home",
        ):
            (root / name).mkdir(mode=0o700)
        self.handoff_scenario_dir.mkdir(mode=0o700, exist_ok=True)
        self.env = {
            "PATH": "/usr/bin:/bin",
            "HOME": str(root / "owner-home"),
            "TMPDIR": str(root / "tmp"),
            "GIT_CONFIG_NOSYSTEM": "1",
        }
        for repo in (self.repo, self.review_repo, self.handoff_repo):
            self.git("init", "-q", repo=repo)
            (repo / "README.txt").write_text("base\n", encoding="utf-8")
            self.git("add", "README.txt", repo=repo)
            self.git("-c", "user.name=Owner", "-c", "user.email=owner@example.invalid", "commit", "-qm", "base", repo=repo)
        self.base_head = self.git("rev-parse", "HEAD").strip()
        self.base_branch = self.git("symbolic-ref", "--short", "HEAD").strip()
        self.review_base_head = self.git("rev-parse", "HEAD", repo=self.review_repo).strip()
        self.handoff_base_head = self.git("rev-parse", "HEAD", repo=self.handoff_repo).strip()

    def git(self, *args, repo=None):
        return subprocess.check_output(["git", *args], cwd=repo or self.repo, env=self.env, text=True, timeout=5)

    @contextmanager
    def daemon(self, configured=True):
        args = [
            BIN / "arteld",
            "--listen",
            "127.0.0.1:0",
            "--data-dir",
            self.root / "db",
            "--token-file",
            self.token,
        ]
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

    def write_fake_revmux(self):
        for tool_name in ("agy", "codex"):
            stub = self.root / "bin" / tool_name
            stub.write_text("#!/bin/sh\nexit 0\n", encoding="utf-8")
            stub.chmod(0o700)
        script_path = self.root / "bin/fake-revmux"
        python_bin = os.path.realpath(sys.executable)
        script = f"""#!{python_bin}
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
        "findings": [{{
            "id": "maj-1", "file": "a.txt", "line": 1, "severity": "major", "confidence": 95,
            "title": "PRIVATE_REVMUX_FINDING_CANARY", "body": "PRIVATE_REVMUX_BODY_CANARY",
            "fix": "Set v2-fixed", "verdict": "confirmed", "sources": ["reviewer"], "lenses": ["bugs"],
        }}],
        "open_questions": [],
        "gate_passed": False,
        "gating_count": 1,
        "stats": {{
            "started_at": "2026-12-15T12:00:00Z",
            "finished_at": "2026-12-15T12:00:04.1Z",
            "duration_ms": 4100,
            "tokens": 12000,
            "stages": [
                {{"name": "find", "duration_ms": 3000, "tokens": 10000}},
                {{"name": "verify", "duration_ms": 1100, "tokens": 2000}},
            ],
        }},
    }}))
    sys.exit(1)

manifest = {{
    "task": task,
    "run": run_name,
    "profile": profile,
    "scope_path": scope_path,
    "started_at": "2026-12-15T12:05:00Z",
    "finished_at": "2026-12-15T12:05:02.3Z",
    "duration_ms": 2300,
    "tokens": 6500,
    "degraded": [],
    "prompts": [{{"text": "PRIVATE_MANIFEST_PROMPT_CANARY"}}],
    "agents": [
        {{"name": "reviewer", "degraded": False, "tokens": 4500}},
        {{"name": "adversarial", "degraded": False, "tokens": 2000}},
    ],
    "stages": [
        {{"name": "find", "duration_ms": 1800, "tokens": 4500}},
        {{"name": "verify", "duration_ms": 500, "tokens": 2000}},
    ],
}}
(round_dir / "manifest.json").write_text(json.dumps(manifest), encoding="utf-8")
print(json.dumps({{
    "scope": {{"task": task, "run": run_name, "scope_path": scope_path}},
    "sources": {{
        "expected": 2, "reported": 2, "degraded": [],
        "agents": [
            {{"name": "reviewer", "degraded": False}},
            {{"name": "adversarial", "degraded": False}},
        ],
    }},
    "findings": [],
    "open_questions": [],
    "gate_passed": True,
    "gating_count": 0,
}}))
sys.exit(0)
"""
        script_path.write_text(script, encoding="utf-8")
        script_path.chmod(0o700)
        return script_path

    def bootstrap(self):
        fake_revmux = self.write_fake_revmux()
        with self.daemon(configured=False):
            conn = VerifiedHTTPSConnection(self.endpoint.removeprefix("https://"), timeout=5)
            try:
                for attr, payload in (
                    ("project", {"name": "Stats ACP pilot", "root_path": str(self.repo)}),
                    ("review_project", {"name": "Stats revmux pilot", "root_path": str(self.review_repo), "review_mode": "revmux"}),
                    ("handoff_project", {"name": "Stats handoff pilot", "root_path": str(self.handoff_repo)}),
                ):
                    conn.request(
                        "POST",
                        "/v1/projects",
                        json.dumps(payload),
                        {
                            "Authorization": "Bearer " + self.token.read_text().strip(),
                            "Idempotency-Key": str(uuid.uuid4()),
                            "Content-Type": "application/json",
                        },
                    )
                    response = conn.getresponse()
                    assert response.status == 201, response.status
                    setattr(self, attr, json.load(response)["id"])
            finally:
                conn.close()
        python_bin = os.path.realpath(sys.executable)
        command = [python_bin, "-B", str(AGENT), "stats-e2e"]
        profiles = {
            role: {"command": command, "home": str(self.root / role), "model": model}
            for role, model in (("coordinator", "gpt-6.2-astra"), ("developer", "gemini-pro-orchestrator-neon"))
        }
        profiles["coordinator"]["level"] = {"id": "reasoning_effort", "value": "high"}
        review_profiles = dict(profiles)
        review_profiles["review"] = {
            "binary": str(fake_revmux),
            "config_dir": str(self.root / "revmux-config"),
            "home": str(self.root / "revmux-home"),
            "path_dirs": [str(self.root / "bin"), str(Path(python_bin).parent)],
            "timeout_seconds": 30,
            "initial_profile": "hybrid",
            "confirm_profile": "hybrid-final",
            "max_rounds": 3,
        }
        handoff_cmd = [python_bin, "-B", str(AGENT), "handoff-e2e", "", str(self.handoff_scenario_path)]
        handoff_profiles = {
            role: {"command": handoff_cmd, "home": str(self.root / ("handoff-" + role)), "model": model}
            for role, model in (("coordinator", "gpt-6.2-astra"), ("developer", "gemini-pro-orchestrator-neon"))
        }
        handoff_profiles["coordinator"]["level"] = {"id": "reasoning_effort", "value": "high"}
        self.config.write_text(json.dumps({
            "artelctl": str(BIN / "artelctl"),
            "projects": {
                self.project: profiles,
                self.review_project: review_profiles,
                self.handoff_project: handoff_profiles,
            },
        }))
        self.config.chmod(0o600)

    def req_cli(self, command, *args):
        if command == "create" and "--protocol" not in args and "--execution-mode" not in args:
            args = (*args, "--protocol", "review_flow_v1")
        out = subprocess.check_output(
            [BIN / "artelctl", "requests", command, "--endpoint", self.endpoint, "--token-file", self.token, *args],
            env=self.env,
            text=True,
            timeout=5,
        )
        return json.loads(out)

    def stats_cli(self, subcommand, *args):
        result = subprocess.run(
            [BIN / "artelctl", "stats", subcommand, "--endpoint", self.endpoint, "--token-file", self.token, *args],
            env=self.env,
            capture_output=True,
            text=True,
            timeout=5,
        )
        assert result.returncode == 0, f"stats {subcommand} failed ({result.returncode}): {result.stderr}"
        assert result.stderr == "", result.stderr
        return json.loads(result.stdout)

    def flow_cli(self, subcommand, *args, expect_ok=True):
        result = subprocess.run(
            [BIN / "artelctl", "flow", subcommand, "--endpoint", self.endpoint, "--token-file", self.token, *args],
            env=self.env,
            capture_output=True,
            text=True,
            timeout=5,
        )
        if expect_ok:
            assert result.returncode == 0, f"flow {subcommand} failed ({result.returncode}): {result.stderr}"
            assert result.stderr == "", result.stderr
            return json.loads(result.stdout)
        assert result.returncode != 0, f"expected flow {subcommand} failure, got stdout={result.stdout}"
        return result.stderr

    def check_flow_units_and_restart(self):
        # Create a target_branch flow unit with two attempts, check registration,
        # negative checks (wrong revision & accounting-only cancel), and restart-safe confirm.
        r1 = self.req_cli(
            "create", "--project", self.project, "--goal", "Completed with partial usage",
            "--flow-target", "main", "--flow-timezone", "UTC",
        )
        unit_id = r1["flow_unit_id"]
        assert unit_id, r1
        res1 = self.wait_until("flow attempt 1 result", lambda: self.req_cli("result", "--request", r1["id"])["result"])
        assert res1["revision"]

        r2 = self.req_cli(
            "create", "--project", self.project, "--goal", "Completed with partial usage",
            "--flow-previous-request", r1["id"],
        )
        assert r2["flow_unit_id"] == unit_id, (r2, unit_id)
        res2 = self.wait_until("flow attempt 2 result", lambda: self.req_cli("result", "--request", r2["id"])["result"])
        rev2 = res2["revision"]
        chk = self.flow_cli(
            "check-start", "--unit", unit_id, "--request", r2["id"],
            "--kind", "ci", "--attempt", "1",
            "--base-revision", self.base_head, "--head-revision", rev2,
        )
        self.flow_cli("check-finish", "--unit", unit_id, "--check", chk["id"], "--outcome", "passed")

        # Negative check: mismatched revision rejected.
        bad_rev = ("0" if rev2[0] != "0" else "1") + rev2[1:]
        delivered_at = datetime.now(timezone.utc).isoformat().replace("+00:00", "Z")
        self.flow_cli(
            "confirm", "--unit", unit_id, "--request", r2["id"], "--revision", bad_rev,
            "--delivered-at", delivered_at, "--target-branch", "main", "--target-revision", rev2,
            expect_ok=False,
        )

        confirm_key = str(uuid.uuid4())
        confirmed = self.flow_cli(
            "confirm", "--unit", unit_id, "--request", r2["id"], "--revision", rev2,
            "--delivered-at", delivered_at, "--target-branch", "main", "--target-revision", rev2,
            "--request-id", confirm_key,
        )
        assert confirmed["outcome"] == "delivered" and confirmed["delivery_source"] == "owner_confirm_done", confirmed

        # Separate unit cancelled for accounting only.
        r_cancel = self.req_cli("create", "--project", self.project, "--goal", "Live work with missing usage and owner decision")
        cancel_res = self.flow_cli("cancel", "--unit", r_cancel["flow_unit_id"], "--request", r_cancel["id"], "--reason", "cancel accounting probe")
        assert cancel_res["unit"]["outcome"] == "cancelled" and cancel_res["accounting_only_note"], cancel_res

        flow_rep = self.stats_cli("flow", "--project", self.project, "--list", "delivered")
        assert flow_rep["summary"]["throughput"]["target_branch"] >= 1, flow_rep["summary"]
        hist = self.stats_cli("flow", "--project", self.project, "--snapshot", flow_rep["snapshot_id"], "--unit", unit_id)
        assert len(hist["unit"]["attempts"]) == 2, hist["unit"]
        assert len(hist["unit"]["attempts"][1]["external_checks"]) == 1, hist["unit"]
        return unit_id, r2["id"], rev2, delivered_at, confirm_key, confirmed

    def submit(self, goal, project=None):
        return self.req_cli("create", "--project", project or self.project, "--goal", goal)["id"]

    def wait_until(self, label, predicate, timeout=20):
        deadline = time.monotonic() + timeout
        while time.monotonic() < deadline:
            value = predicate()
            if value:
                return value
            time.sleep(0.05)
        raise AssertionError(f"timed out waiting for {label}")

    def check_completed_views(self, r_done):
        cards = self.req_cli("cards", "--request", r_done)["items"]
        assert len(cards) == 1
        c_done = cards[0]["id"]

        req_rep = self.stats_cli("request", "--request", r_done)
        assert req_rep["flow"]["state"] == "done"
        assert req_rep["quality"]["review_returns"] == 1
        assert req_rep["autonomy"]["completed_without_recorded_owner_help"] is True
        assert_handoff_reliability(req_rep["reliability"])
        assert req_rep["reliability"]["handoff_fact_messages"] == 0
        assert req_rep["reliability"]["confirmed_owner_unblocks"] == 0
        if req_rep["reliability"]["completed_turns"] > 0:
            assert req_rep["reliability"]["owner_unblocks_per_100_completed_turns"] == 0
        usage = req_rep["usage"]
        assert usage["acp_turns"] == 7
        assert usage["model_calls"] == {
            "total": 5, "overflow": False, "reported_turns": 4, "missing_turns": 3, "total_turns": 7,
        }
        assert usage["input_tokens"]["total"] == 750 and usage["input_tokens"]["reported_turns"] == 7
        assert usage["output_tokens"]["total"] == 185 and usage["output_tokens"]["reported_turns"] == 7
        assert usage["cached_read_tokens"] == {
            "total": 15, "overflow": False, "reported_turns": 3, "missing_turns": 4, "total_turns": 7,
        }
        assert usage["thought_tokens"] == {
            "total": 20, "overflow": False, "reported_turns": 1, "missing_turns": 6, "total_turns": 7,
        }
        assert usage["total_tokens"] == {
            "total": None, "overflow": False, "reported_turns": 0, "missing_turns": 7, "total_turns": 7,
        }
        assert usage["cost"]["reported_turns"] == 4 and usage["cost"]["missing_turns"] == 3
        usd, = usage["cost"]["by_currency"]
        assert usd["currency"] == "USD" and not usd["overflow"] and abs(usd["total"] - 0.50) < 1e-9

        task_rep = self.stats_cli("task", "--card", c_done, "--request", r_done)
        assert task_rep["card_id"] == c_done and task_rep["flow"]["state"] == "done"
        assert task_rep["quality"]["review_returns"] == 1 and task_rep["quality"]["first_pass_accepted"] is False
        assert task_rep["developer_effort"]["claimed_turns"] == 3
        assert task_rep["usage"]["acp_turns"] == 3
        assert task_rep["usage"]["model_calls"]["total"] is None
        assert task_rep["usage"]["cost"]["by_currency"] == []
        return c_done

    def check_live_and_missing_usage_views(self, r_wait, r_run, r_queue):
        proj = self.stats_cli("project", "--project", self.project, "--json")
        assert_handoff_reliability(proj["reliability"])
        assert proj["reliability"]["handoff_fact_messages"] == 0
        serialized = json.dumps(proj)
        for secret_text in ("Which public label?", "What value?", "Review: add a final newline."):
            assert secret_text not in serialized, f"leaked private text: {secret_text}"

        counts = proj["live"]["counts"]
        assert counts["running_assignments"] == 1
        assert counts["queued_assignments"] == 1
        assert counts["waiting_for_owner_decisions"] == 1
        running = proj["live"]["running"][0]
        assert running["request_id"] == r_run and running["role"] == "developer"
        assert running["turn_phase"] == "running" and running["adapter"] == "agy" and running["elapsed_ms"] >= 0
        queued = proj["live"]["queued"][0]
        assert queued["request_id"] == r_queue and queued["role"] == "coordinator"
        assert queued["queued_since"] is not None and queued["elapsed_ms"] is not None
        waiting = proj["live"]["waiting_for_owner"][0]
        assert waiting["request_id"] == r_wait and waiting["blocker_kind"] == "owner_decision"
        assert proj["effort"]["developer"]["open_turns"] == 1

        wait_rep = self.stats_cli("request", "--request", r_wait)
        assert wait_rep["live"]["counts"]["waiting_for_owner_decisions"] == 1
        wait_usage = wait_rep["usage"]
        assert wait_usage["acp_turns"] == 1
        for field in (
            "model_calls", "input_tokens", "output_tokens",
            "cached_read_tokens", "cached_write_tokens", "thought_tokens", "total_tokens",
        ):
            assert wait_usage[field] == {
                "total": None, "overflow": False, "reported_turns": 0, "missing_turns": 1, "total_turns": 1,
            }, (field, wait_usage[field])
        assert wait_usage["cost"] == {"by_currency": [], "reported_turns": 0, "missing_turns": 1, "total_turns": 1}

    def check_agents_and_historical_and_auth(self, r_done, c_done, r_wait, hist_from, hist_to):
        all_done = self.stats_cli("agents", "--request", r_done)
        assert len(all_done["groups"]) == 2
        coord_group = next(g for g in all_done["groups"] if g["key"]["role"] == "coordinator")
        coord_profile = coord_group["key"]["profile_key"]
        assert coord_profile
        dev_group = next(g for g in all_done["groups"] if g["key"]["role"] == "developer")
        dev_profile = dev_group["key"]["profile_key"]
        assert dev_profile and dev_profile != coord_profile

        proj_coord = self.stats_cli("agents", "--project", self.project, "--role", "coordinator", "--adapter", "codex")
        assert len(proj_coord["groups"]) == 1 and proj_coord["groups"][0]["key"]["profile_key"] == coord_profile

        filtered = self.stats_cli(
            "agents",
            "--request", r_done,
            "--role", "coordinator",
            "--adapter", "codex",
            "--profile", coord_profile,
            "--model", "gpt-6.2-astra",
        )
        assert len(filtered["groups"]) == 1
        assert filtered["groups"][0]["key"]["profile_key"] == coord_profile
        assert filtered["totals"] == {
            "effort": filtered["groups"][0]["effort"],
            "reliability": filtered["groups"][0]["reliability"],
            "usage": filtered["groups"][0]["usage"],
        }
        assert filtered["totals"]["usage"]["cached_read_tokens"] == {
            "total": 0, "overflow": False, "reported_turns": 1, "missing_turns": 3, "total_turns": 4,
        }

        wrong_profile = self.stats_cli(
            "agents",
            "--request", r_done,
            "--role", "coordinator",
            "--adapter", "codex",
            "--profile", dev_profile,
            "--model", "gpt-6.2-astra",
        )
        assert wrong_profile["groups"] == []
        assert wrong_profile["totals"]["effort"]["claimed_turns"] == 0
        assert wrong_profile["totals"]["effort"]["overlapping_turns"] == 0
        assert wrong_profile["totals"]["reliability"]["total_turns"] == 0
        assert wrong_profile["totals"]["usage"]["acp_turns"] == 0

        dev_filtered = self.stats_cli(
            "agents", "--project", self.project, "--role", "developer", "--adapter", "agy", "--card", c_done,
        )
        assert len(dev_filtered["groups"]) == 1
        assert dev_filtered["totals"]["usage"]["acp_turns"] == 3
        assert dev_filtered["totals"]["usage"]["model_calls"]["total"] is None

        hist_proj = self.stats_cli("project", "--project", self.project, "--from", hist_from, "--to", hist_to)
        assert hist_proj["flow"]["requests_incoming"] == 1
        assert hist_proj["flow"]["requests_completed"] == 1
        assert hist_proj["flow"]["requests_backlog"]["total"] == 0
        assert hist_proj["live"]["counts"]["running_assignments"] == 1

        hist_wait = self.stats_cli("request", "--request", r_wait, "--from", hist_from, "--to", hist_to)
        assert hist_wait["flow"]["state"] == "not_created"

        grant_path = self.root / "private/coord.grant"
        subprocess.check_output(
            [
                BIN / "artelctl", "requests", "credential",
                "--endpoint", self.endpoint, "--token-file", self.token,
                "--request", r_done, "--participant", "coordinator", "--output", grant_path,
            ],
            env=self.env, text=True, timeout=5,
        )
        grant = json.loads(grant_path.read_text())
        scoped_token = self.root / "private/coord.token"
        scoped_token.write_text(grant["token"] + "\n")
        scoped_token.chmod(0o600)

        denied = subprocess.run(
            [BIN / "artelctl", "stats", "agents", "--endpoint", self.endpoint, "--token-file", scoped_token],
            env=self.env, capture_output=True, text=True, timeout=5,
        )
        assert denied.returncode == 1 and "HTTP 401" in denied.stderr, (denied.returncode, denied.stderr)

        conn = VerifiedHTTPSConnection(self.endpoint.removeprefix("https://"), timeout=5)
        try:
            conn.request(
                "GET", "/v1/stats/agents", None,
                {"Authorization": "Bearer " + grant["token"], "X-Artel-Participant": "coordinator"},
            )
            assert conn.getresponse().status == 401
        finally:
            conn.close()

        missing = subprocess.run(
            [BIN / "artelctl", "stats", "agents", "--endpoint", self.endpoint, "--token-file", self.root / "private/missing.token"],
            env=self.env, capture_output=True, text=True, timeout=5,
        )
        assert missing.returncode == 1

        bad_flag = subprocess.run(
            [BIN / "artelctl", "stats", "project", "--project", self.project, "--as-of", hist_to, "--endpoint", self.endpoint, "--token-file", self.token],
            env=self.env, capture_output=True, text=True, timeout=5,
        )
        assert bad_flag.returncode == 2

    def strip_as_of(self, report):
        clone = json.loads(json.dumps(report))
        clone["window"]["as_of"] = "<as_of>"
        for iv in clone["acp"]["intervals"]:
            iv["window"]["as_of"] = "<as_of>"
        return clone

    def check_review_rounds_major_rework_pass(self, r_rev):
        rep1 = self.stats_cli("reviews", "--request", r_rev)
        serialized = json.dumps(rep1)
        for canary in (
            "PRIVATE_REVMUX_FINDING_CANARY",
            "PRIVATE_REVMUX_BODY_CANARY",
            "PRIVATE_MANIFEST_PROMPT_CANARY",
            str(self.root),
            "scope.md",
            "Review rework major:",
        ):
            assert canary not in serialized, f"leaked private content {canary}"

        assert rep1["project_id"] == self.review_project
        assert rep1["request_id"] == r_rev
        assert rep1["request_state"] == "done"
        assert rep1["review_required"] is True

        # Revmux summary strictly separate from ACP, zero double-summing of stages/agents.
        rev_sum = rep1["revmux"]
        assert rev_sum["total_rounds"] == 2 and rev_sum["active_rounds"] == 0
        assert rev_sum["by_state"]["failed"] == 1 and rev_sum["by_state"]["passed"] == 1
        assert rev_sum["by_telemetry_status"]["complete"] == 2
        assert rev_sum["duration_ms"] == {
            "total": 6400, "overflow": False, "reported_rounds": 2, "missing_rounds": 0, "total_rounds": 2,
        }
        assert rev_sum["tokens"] == {
            "total": 18500, "overflow": False, "reported_rounds": 2, "missing_rounds": 0, "total_rounds": 2,
        }

        rounds = rep1["rounds"]
        assert len(rounds) == 2
        r1, r2 = rounds
        assert r1["round"] == 1 and r1["cycle"] == 1 and r1["profile"] == "hybrid"
        assert r1["state"] == "failed" and r1["gate_passed"] is False and r1["gating_count"] == 1 and r1["degraded"] is False
        assert r1["revmux"]["status"] == "complete" and r1["revmux"]["source"] == "report"
        assert r1["revmux"]["duration_ms"] == 4100 and r1["revmux"]["tokens"] == 12000

        assert r2["round"] == 2 and r2["cycle"] == 1 and r2["profile"] == "hybrid-final"
        assert r2["state"] == "passed" and r2["gate_passed"] is True and r2["gating_count"] == 0 and r2["degraded"] is False
        assert r2["revmux"]["status"] == "complete" and r2["revmux"]["source"] == "manifest"
        assert r2["revmux"]["duration_ms"] == 2300 and r2["revmux"]["tokens"] == 6500
        assert r1["head_revision"] != r2["head_revision"] and r1["base_revision"] == self.review_base_head

        # ACP intervals: before_first_review, during_review(1), between_reviews(1->2), during_review(2), after_last_review.
        intervals = rep1["acp"]["intervals"]
        assert [iv["kind"] for iv in intervals] == [
            "before_first_review", "during_review", "between_reviews", "during_review", "after_last_review",
        ]
        iv_before, iv_d1, iv_between, iv_d2, iv_after = intervals
        assert iv_before["effort"]["coordinator"]["claimed_turns"] >= 1
        assert iv_before["effort"]["developer"]["claimed_turns"] >= 1
        assert iv_before["usage"]["input_tokens"]["total"] > 0
        assert iv_before["usage"]["cached_read_tokens"]["total"] == 0
        assert iv_before["usage"]["cached_read_tokens"]["reported_turns"] == 1
        assert iv_before["usage"]["total_tokens"]["total"] is None
        assert iv_d1["effort"]["total"]["claimed_turns"] == 0 and iv_d1["usage"]["acp_turns"] == 0
        assert iv_between["effort"]["coordinator"]["claimed_turns"] >= 1
        assert iv_between["effort"]["developer"]["claimed_turns"] >= 1
        assert iv_between["usage"]["input_tokens"]["total"] > 0
        assert iv_d2["effort"]["total"]["claimed_turns"] == 0 and iv_d2["usage"]["acp_turns"] == 0
        # Post-pass work is coordinator close only, never misattributed to developer fixes.
        assert iv_after["effort"]["coordinator"]["claimed_turns"] >= 1
        assert iv_after["effort"]["developer"]["claimed_turns"] == 0

        # Sums across intervals must match acp.totals exactly (zero double counting, zero gaps).
        totals = rep1["acp"]["totals"]
        assert sum(iv["effort"]["total"]["claimed_turns"] for iv in intervals) == totals["effort"]["total"]["claimed_turns"]
        assert sum(iv["usage"]["acp_turns"] for iv in intervals) == totals["usage"]["acp_turns"]
        assert sum(iv["usage"]["input_tokens"]["total"] or 0 for iv in intervals) == totals["usage"]["input_tokens"]["total"]
        assert sum(iv["usage"]["output_tokens"]["total"] or 0 for iv in intervals) == totals["usage"]["output_tokens"]["total"]

        # Repeated read must keep all completed metrics identical.
        time.sleep(0.02)
        rep2 = self.stats_cli("reviews", "--request", r_rev)
        assert self.strip_as_of(rep1) == self.strip_as_of(rep2)

        # Scoped assignment grant must be rejected with HTTP 401 on stats reviews.
        grant_path = self.root / "private/rev-coord.grant"
        subprocess.check_output(
            [
                BIN / "artelctl", "requests", "credential",
                "--endpoint", self.endpoint, "--token-file", self.token,
                "--request", r_rev, "--participant", "coordinator", "--output", grant_path,
            ],
            env=self.env, text=True, timeout=5,
        )
        grant = json.loads(grant_path.read_text())
        scoped_token = self.root / "private/rev-coord.token"
        scoped_token.write_text(grant["token"] + "\n")
        scoped_token.chmod(0o600)
        denied = subprocess.run(
            [BIN / "artelctl", "stats", "reviews", "--request", r_rev, "--endpoint", self.endpoint, "--token-file", scoped_token],
            env=self.env, capture_output=True, text=True, timeout=5,
        )
        assert denied.returncode == 1 and "HTTP 401" in denied.stderr, (denied.returncode, denied.stderr)
        return rep1

    def check_handoff_fact_metrics(self):
        tmp = self.handoff_scenario_path.with_suffix(".tmp")
        tmp.write_text(json.dumps({
            "scenario": "success",
            "dir": str(self.handoff_scenario_dir),
            "fresh_coordinator_session": True,
        }), encoding="utf-8")
        tmp.replace(self.handoff_scenario_path)
        r_handoff = self.submit("Handoff stats success", project=self.handoff_project)
        self.wait_until(
            "coordinator verified server handoff fact",
            lambda: any(m["author"] == "coordinator" and m["recipient"] == "owner"
                        and m["text"] == "Coordinator inspected server handoff fact."
                        for m in self.req_cli("channel", "--request", r_handoff)["items"]),
            timeout=30,
        )
        self.wait_until(
            "handoff fact turn closed",
            lambda: self.stats_cli("request", "--request", r_handoff)["reliability"]["completed_turns"] == 3,
            timeout=20,
        )
        report = self.stats_cli("project", "--project", self.handoff_project, "--json")
        rel = report["reliability"]
        assert rel["handoff_fact_messages"] == 1, rel
        assert rel["completed_turns"] == 3 and rel["confirmed_owner_unblocks"] == 0, rel
        assert rel["owner_unblocks_per_100_completed_turns"] == 0, rel
        assert report["usage"]["acp_turns"] == 3, report["usage"]
        assert_handoff_reliability(rel)
        serialized = json.dumps(report)
        logged = [json.loads(line) for line in (self.handoff_scenario_dir / "turns").read_text(encoding="utf-8").splitlines() if line]
        for _, session in logged:
            assert session not in serialized, f"stats leaked session {session}"
        for private in ("Server-side handoff recovery", "saved-developer.grant", "injected-marker"):
            assert private not in serialized, f"stats leaked {private}: {serialized}"
        self.wait_until(
            "handoff request idle",
            lambda: self.stats_cli("request", "--request", r_handoff)["live"]["running"] == [],
            timeout=20,
        )
        assert self.git("rev-parse", "HEAD", repo=self.handoff_repo).strip() == self.handoff_base_head
        assert self.git("status", "--porcelain", repo=self.handoff_repo) == ""

    def run(self):
        self.bootstrap()
        with self.daemon():
            hist_from = datetime.now(timezone.utc).isoformat().replace("+00:00", "Z")
            r_done = self.submit("Completed with partial usage")
            self.wait_until("completed request result", lambda: self.req_cli("result", "--request", r_done)["result"])
            time.sleep(0.02)
            hist_to = datetime.now(timezone.utc).isoformat().replace("+00:00", "Z")
            time.sleep(0.02)

            r_rev = self.submit("Review rework major: stats rounds", project=self.review_project)
            self.wait_until(
                "review rework major completed and closed",
                lambda: self.req_cli("result", "--request", r_rev)["result"],
                timeout=30,
            )
            self.wait_until(
                "review rework major final ACP turn closed",
                lambda: self.stats_cli("reviews", "--request", r_rev)["acp"]["totals"]["effort"]["total"]["open_turns"] == 0,
            )
            rev_before_restart = self.check_review_rounds_major_rework_pass(r_rev)

            r_wait = self.submit("Live work with missing usage and owner decision")
            self.wait_until("owner decision", lambda: self.req_cli("decisions", "--request", r_wait)["items"])
            self.wait_until(
                "owner wait settled",
                lambda: self.stats_cli("request", "--request", r_wait)["effort"]["coordinator"]["open_turns"] == 0,
            )

            r_run = self.submit("Live running work")
            run_ws = self.wait_until(
                "r_run ready workspace",
                lambda: (lambda w: w if w and w["state"] == "ready" else None)(self.req_cli("show", "--request", r_run)["workspace"]),
            )
            run_wt = Path(run_ws["path"])
            self.wait_until("live running developer turn", (run_wt / "stats-live-running").exists)
            r_queue = self.submit("Queued behind running slot")
            self.wait_until(
                "live running + queued + owner wait",
                lambda: (
                    lambda c: c["running_assignments"] == 1
                    and c["queued_assignments"] == 1
                    and c["waiting_for_owner_decisions"] == 1
                )(self.stats_cli("project", "--project", self.project)["live"]["counts"]),
            )

            c_done = self.check_completed_views(r_done)
            self.check_live_and_missing_usage_views(r_wait, r_run, r_queue)
            self.check_agents_and_historical_and_auth(r_done, c_done, r_wait, hist_from, hist_to)
            self.check_handoff_fact_metrics()

            (run_wt / "stats-release-running").touch()
            flow_ctx = self.check_flow_units_and_restart()
            assert self.git("rev-parse", "HEAD").strip() == self.base_head
            assert self.git("symbolic-ref", "--short", "HEAD").strip() == self.base_branch
            assert self.git("status", "--porcelain") == ""

        # Remove revmux artifacts before restart to prove stats reviews reads strictly from SQLite.
        reviews_dir = self.root / "db.reviews"
        if reviews_dir.exists():
            shutil.rmtree(reviews_dir)
        with self.daemon():
            rev_after_restart = self.stats_cli("reviews", "--request", r_rev)
            assert self.strip_as_of(rev_before_restart) == self.strip_as_of(rev_after_restart)
            unit_id, r2_id, rev2, delivered_at, confirm_key, confirmed_before = flow_ctx
            confirmed_replay = self.flow_cli(
                "confirm", "--unit", unit_id, "--request", r2_id, "--revision", rev2,
                "--delivered-at", delivered_at, "--target-branch", "main", "--target-revision", rev2,
                "--request-id", confirm_key,
            )
            assert confirmed_replay == confirmed_before, (confirmed_before, confirmed_replay)
            assert self.git("rev-parse", "HEAD", repo=self.review_repo).strip() == self.review_base_head
            assert self.git("status", "--porcelain", repo=self.review_repo) == ""


if __name__ == "__main__":
    with tempfile.TemporaryDirectory(prefix="artel-stats-e2e-") as directory:
        os.umask(0o077)
        StatsAcceptance(Path(directory).resolve()).run()
    print("Stats CLI acceptance passed (live monitoring, completed partial usage, review rounds major->rework->pass+restart, missing usage, filters, historical period, auth)")
