"""Exercise live, completed, missing-usage, and filtered stats via artelctl against an isolated daemon."""
from contextlib import contextmanager
from datetime import datetime, timezone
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


class StatsAcceptance:
    def __init__(self, root):
        self.root = root
        self.repo = root / "repo"
        self.token = root / "private/owner.token"
        self.config = root / "private/acp.json"
        for name in ("repo", "private", "owner-home", "coordinator", "developer", "tmp"):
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

    def git(self, *args):
        return subprocess.check_output(["git", *args], cwd=self.repo, env=self.env, text=True, timeout=5)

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
                conn.request(
                    "POST",
                    "/v1/projects",
                    json.dumps({"name": "Stats ACP pilot", "root_path": str(self.repo)}),
                    {
                        "Authorization": "Bearer " + self.token.read_text().strip(),
                        "Idempotency-Key": str(uuid.uuid4()),
                        "Content-Type": "application/json",
                    },
                )
                response = conn.getresponse()
                assert response.status == 201, response.status
                self.project = json.load(response)["id"]
            finally:
                conn.close()
        command = [sys.executable, "-B", str(AGENT), "stats-e2e"]
        profiles = {
            role: {"command": command, "home": str(self.root / role), "model": model}
            for role, model in (("coordinator", "gpt-6.2-astra"), ("developer", "gemini-pro-orchestrator-neon"))
        }
        profiles["coordinator"]["level"] = {"id": "reasoning_effort", "value": "high"}
        self.config.write_text(json.dumps({"artelctl": str(BIN / "artelctl"), "projects": {self.project: profiles}}))
        self.config.chmod(0o600)

    def req_cli(self, command, *args):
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

    def submit(self, goal):
        return self.req_cli("create", "--project", self.project, "--goal", goal)["id"]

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

        conn = http.client.HTTPConnection(self.endpoint.removeprefix("http://"), timeout=5)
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

    def run(self):
        self.bootstrap()
        with self.daemon():
            hist_from = datetime.now(timezone.utc).isoformat().replace("+00:00", "Z")
            r_done = self.submit("Completed with partial usage")
            self.wait_until("completed request result", lambda: self.req_cli("result", "--request", r_done)["result"])
            time.sleep(0.02)
            hist_to = datetime.now(timezone.utc).isoformat().replace("+00:00", "Z")
            time.sleep(0.02)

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

            (run_wt / "stats-release-running").touch()
            assert self.git("rev-parse", "HEAD").strip() == self.base_head
            assert self.git("symbolic-ref", "--short", "HEAD").strip() == self.base_branch
            assert self.git("status", "--porcelain") == ""


if __name__ == "__main__":
    with tempfile.TemporaryDirectory(prefix="artel-stats-e2e-") as directory:
        os.umask(0o077)
        StatsAcceptance(Path(directory).resolve()).run()
    print("Stats CLI acceptance passed (live monitoring, completed partial usage, missing usage, filters, historical period, auth)")
