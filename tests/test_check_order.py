"""Tests for the offline check-order protocol analyzer (scripts/check_order.py)."""
from __future__ import annotations

import contextlib
import importlib.util
import io
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest

ROOT = Path(__file__).resolve().parent.parent
SCRIPT = ROOT / "scripts" / "check_order.py"


def _load_check_order_module():
    spec = importlib.util.spec_from_file_location("artel_check_order", SCRIPT)
    assert spec is not None and spec.loader is not None
    mod = importlib.util.module_from_spec(spec)
    sys.modules[spec.name] = mod
    spec.loader.exec_module(mod)
    return mod


_CHECK_ORDER_MOD = _load_check_order_module()

BASE_A = "40768f4b58645e2696241166ba1a3585b75d7ecd"
BASE_B = "c12e6c91c4233fef1c9750db2f4650139d7ecbb6"
HEAD_1 = "1111111111111111111111111111111111111111"
HEAD_2 = "2222222222222222222222222222222222222222"
MERGE_1 = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"


@contextlib.contextmanager
def _chdir(path: Path):
    prev = os.getcwd()
    os.chdir(path)
    try:
        yield
    finally:
        os.chdir(prev)


def run_cli(
    *args: str,
    cwd: Path | None = None,
    env: dict[str, str] | None = None,
    force_subprocess: bool = False,
) -> subprocess.CompletedProcess[str]:
    if env is None and not force_subprocess:
        out_buf = io.StringIO()
        err_buf = io.StringIO()
        rc = 0
        with _chdir(cwd or ROOT), contextlib.redirect_stdout(out_buf), contextlib.redirect_stderr(err_buf):
            try:
                rc = int(_CHECK_ORDER_MOD.main(list(args)))
            except SystemExit as exc:
                code = exc.code
                if code is None:
                    rc = 0
                elif isinstance(code, int):
                    rc = code
                else:
                    err_buf.write(str(code) + "\n")
                    rc = 1
        return subprocess.CompletedProcess(
            [sys.executable, "-B", str(SCRIPT), *args],
            rc,
            out_buf.getvalue(),
            err_buf.getvalue(),
        )
    run_env = env if env is not None else {"PATH": os.environ.get("PATH", "/usr/bin:/bin")}
    return subprocess.run(
        [sys.executable, "-B", str(SCRIPT), *args],
        cwd=str(cwd or ROOT),
        env=run_env,
        capture_output=True,
        text=True,
        check=False,
        timeout=15,
    )


def write_jsonl(path: Path, events: list[dict[str, object]]) -> None:
    lines = [json.dumps(ev, sort_keys=True) for ev in events]
    path.write_text("\n".join(lines) + ("\n" if lines else ""), encoding="utf-8")


def write_review_json(
    path: Path,
    *,
    task: str,
    run: str,
    started_at: str,
    finished_at: str,
    gate_passed: bool,
    gating_count: int,
    expected: int = 2,
    reported: int = 2,
    degraded: list[str] | None = None,
    extra: dict[str, object] | None = None,
) -> None:
    payload: dict[str, object] = {
        "scope": {"task": task, "run": run},
        "stats": {"started_at": started_at, "finished_at": finished_at},
        "gate_passed": gate_passed,
        "gating_count": gating_count,
        "sources": {
            "expected": expected,
            "reported": reported,
            "degraded": [] if degraded is None else degraded,
        },
    }
    if extra:
        payload.update(extra)
    path.write_text(json.dumps(payload), encoding="utf-8")


def write_pre_mr_log(path: Path, *, head: str, base: str | None, passed: bool, extra_lines: list[str] | None = None) -> None:
    lines = [f"Checking HEAD {head}"]
    if base is not None:
        lines.append(f"Comparing with base {base}")
    else:
        lines.append("Diff base unavailable or not an ancestor; running full local checks.")
    if extra_lines:
        lines.extend(extra_lines)
    if passed:
        lines.append(f"Checks passed for {head}")
    path.write_text("\n".join(lines) + "\n", encoding="utf-8")


class CheckOrderTask1Tests(unittest.TestCase):
    def test_false_success_rejected_for_unconfirmed_base_and_foreign_review(self):
        """Task 1 red-case: rc=0 with unconfirmed base or copied foreign review.json must never confirm pass."""
        with tempfile.TemporaryDirectory(prefix="check-order-") as td:
            root = Path(td)
            write_review_json(
                root / "review-01.json",
                task="other-task",
                run="01-initial",
                started_at="2026-12-25T10:00:01Z",
                finished_at="2026-12-25T10:04:00Z",
                gate_passed=True,
                gating_count=0,
            )
            write_pre_mr_log(root / "pre-mr-01.log", head=HEAD_1, base=None, passed=True)
            events_path = root / "events.jsonl"
            write_jsonl(
                events_path,
                [
                    {"v": 1, "goal": "g1", "event": "commitment", "at": "2026-12-25T09:50:00Z", "pair": 1, "arm": "A", "target_branch": "main"},
                    {"v": 1, "goal": "g1", "event": "review_start", "at": "2026-12-25T10:00:00Z", "round": 1, "base": BASE_A, "head": HEAD_1, "task": "task-g1", "run": "01-initial"},
                    {"v": 1, "goal": "g1", "event": "review_end", "at": "2026-12-25T10:05:00Z", "round": 1, "rc": 0, "report_file": "review-01.json"},
                    {"v": 1, "goal": "g1", "event": "pre_start", "at": "2026-12-25T10:00:00Z", "round": 1, "attempt": 1, "base": BASE_A, "head": HEAD_1},
                    {"v": 1, "goal": "g1", "event": "pre_end", "at": "2026-12-25T10:15:00Z", "attempt": 1, "rc": 0, "log_file": "pre-mr-01.log"},
                ],
            )
            proc = run_cli("report", str(events_path), cwd=root)
            self.assertEqual(proc.returncode, 0, proc.stderr)
            report = json.loads(proc.stdout)
            goal = report["goals"][0]
            self.assertEqual(goal["reviews"][0]["verdict"], "unconfirmed")
            self.assertIn("scope_mismatch", goal["reviews"][0]["issues"])
            self.assertEqual(goal["pre_mr_attempts"][0]["status"], "base_unconfirmed")
            self.assertIn("base_unconfirmed", goal["pre_mr_attempts"][0]["issues"])

    def test_stamp_and_report_round_trip_split_journals_nanoseconds_zones_rc1_pass_and_base_change(self):
        with tempfile.TemporaryDirectory(prefix="check-order-") as td:
            root = Path(td)
            coord_log = root / "events.jsonl"
            checks_log = root / "checks.jsonl"

            stamps = [
                (coord_log, ["stamp", "commitment", "--goal", "g1", "--pair", "1", "--arm", "B", "--target-branch", "main", "--at", "2026-12-25T14:50:00+05:00"]),
                (coord_log, ["stamp", "review_start", "--goal", "g1", "--round", "1", "--base", BASE_A, "--head", HEAD_1, "--task", "t1", "--run", "01-initial", "--at", "2026-12-25T15:00:00.100000000+05:00"]),
                (coord_log, ["stamp", "review_end", "--goal", "g1", "--round", "1", "--rc", "1", "--report-file", "r1.json", "--at", "2026-12-25T10:05:00.500000000Z"]),
                (checks_log, ["stamp", "pre_start", "--goal", "g1", "--round", "1", "--attempt", "1", "--base", BASE_A, "--head", HEAD_1, "--at", "2026-12-25T10:06:00Z"]),
                (checks_log, ["stamp", "pre_end", "--goal", "g1", "--attempt", "1", "--rc", "0", "--log-file", "p1.log", "--at", "2026-12-25T10:20:00Z"]),
                # Second run on same SHA and then new base on round 2 / attempt 2
                (checks_log, ["stamp", "pre_start", "--goal", "g1", "--round", "1", "--attempt", "2", "--base", BASE_A, "--head", HEAD_1, "--at", "2026-12-25T10:21:00Z"]),
                (checks_log, ["stamp", "pre_end", "--goal", "g1", "--attempt", "2", "--rc", "0", "--log-file", "p2.log", "--at", "2026-12-25T10:35:00Z"]),
                (coord_log, ["stamp", "review_start", "--goal", "g1", "--round", "2", "--base", BASE_B, "--head", HEAD_1, "--task", "t1", "--run", "02-rebase", "--at", "2026-12-25T10:36:00Z"]),
                (coord_log, ["stamp", "review_end", "--goal", "g1", "--round", "2", "--rc", "0", "--report-file", "r2.json", "--at", "2026-12-25T10:40:00Z"]),
                (checks_log, ["stamp", "pre_start", "--goal", "g1", "--round", "2", "--attempt", "3", "--base", BASE_B, "--head", HEAD_1, "--at", "2026-12-25T10:41:00Z"]),
                (checks_log, ["stamp", "pre_end", "--goal", "g1", "--attempt", "3", "--rc", "0", "--log-file", "p3.log", "--at", "2026-12-25T10:55:00Z"]),
            ]
            for target, args in stamps:
                proc = run_cli(*args, cwd=root)
                self.assertEqual(proc.returncode, 0, f"{args}: {proc.stderr}")
                with target.open("a", encoding="utf-8") as fh:
                    fh.write(proc.stdout)

            # r1 passes even with rc=1 (minor findings only, gate_passed=true, gating_count=0, degraded=[])
            write_review_json(
                root / "r1.json",
                task="t1",
                run="01-initial",
                started_at="2026-12-25T15:00:00.123456789+05:00",
                finished_at="2026-12-25T15:05:00.123456789+05:00",
                gate_passed=True,
                gating_count=0,
            )
            write_review_json(
                root / "r2.json",
                task="t1",
                run="02-rebase",
                started_at="2026-12-25T10:36:01Z",
                finished_at="2026-12-25T10:39:01Z",
                gate_passed=True,
                gating_count=0,
            )
            write_pre_mr_log(root / "p1.log", head=HEAD_1, base=BASE_A, passed=True)
            write_pre_mr_log(root / "p2.log", head=HEAD_1, base=BASE_A, passed=True)
            write_pre_mr_log(root / "p3.log", head=HEAD_1, base=BASE_B, passed=True)

            # Stamp without --at also produces valid UTC RFC3339
            now_stamp = run_cli("stamp", "first_edit", "--goal", "g1", "--round", "1", cwd=root)
            self.assertEqual(now_stamp.returncode, 0, now_stamp.stderr)
            parsed_now = json.loads(now_stamp.stdout)
            self.assertTrue(parsed_now["at"].endswith("Z"))

            proc1 = run_cli("report", str(coord_log), str(checks_log), cwd=root)
            proc2 = run_cli("report", str(checks_log), str(coord_log), cwd=root)
            self.assertEqual(proc1.returncode, 0, proc1.stderr)
            self.assertEqual(proc2.returncode, 0, proc2.stderr)
            self.assertEqual(proc1.stdout, proc2.stdout)

            report = json.loads(proc1.stdout)
            goal = report["goals"][0]
            self.assertEqual(goal["reviews"][0]["verdict"], "pass")
            self.assertEqual(goal["reviews"][0]["duration_ms"], 300_000)
            self.assertEqual(goal["reviews"][1]["verdict"], "pass")
            self.assertEqual(goal["reviews"][1]["base"], BASE_B)
            self.assertEqual(goal["pre_mr_attempts"][0]["status"], "passed")
            self.assertEqual(goal["pre_mr_attempts"][1]["status"], "passed")
            self.assertEqual(goal["pre_mr_attempts"][2]["status"], "passed")
            self.assertEqual(goal["check_costs"]["same_sha_pre_mr_repeats"], 1)
            self.assertEqual(goal["check_costs"]["revision_changes"], 1)

    def test_duplicates_identical_deduped_and_conflicting_rejected(self):
        with tempfile.TemporaryDirectory(prefix="check-order-") as td:
            root = Path(td)
            ev1 = {"v": 1, "goal": "g1", "event": "commitment", "at": "2026-12-25T10:00:00Z", "pair": 1, "arm": "A", "target_branch": "main"}
            ev_same_instant = {"v": 1, "goal": "g1", "event": "commitment", "at": "2026-12-25T15:00:00+05:00", "pair": 1, "arm": "A", "target_branch": "main"}
            p_ok = root / "ok.jsonl"
            write_jsonl(p_ok, [ev1, ev_same_instant])
            proc_ok = run_cli("report", str(p_ok), cwd=root)
            self.assertEqual(proc_ok.returncode, 0, proc_ok.stderr)

            ev_conflict = dict(ev1, arm="B")
            p_bad = root / "bad.jsonl"
            write_jsonl(p_bad, [ev1, ev_conflict])
            proc_bad = run_cli("report", str(p_bad), cwd=root)
            self.assertEqual(proc_bad.returncode, 1)

    def test_unfinished_missing_artifact_incomplete_sources_degraded_out_of_bounds_and_rc2(self):
        with tempfile.TemporaryDirectory(prefix="check-order-") as td:
            root = Path(td)
            # Round 1: unfinished (no review_end)
            # Round 2: missing report file
            # Round 3: reported < expected with empty degraded
            # Round 4: degraded non-empty
            # Round 5: stats.finished_at outside review_end.at
            # Round 6: rc=2
            write_review_json(
                root / "r3.json",
                task="t",
                run="r3",
                started_at="2026-12-25T10:20:01Z",
                finished_at="2026-12-25T10:21:00Z",
                gate_passed=True,
                gating_count=0,
                expected=2,
                reported=1,
                degraded=[],
            )
            write_review_json(
                root / "r4.json",
                task="t",
                run="r4",
                started_at="2026-12-25T10:30:01Z",
                finished_at="2026-12-25T10:31:00Z",
                gate_passed=True,
                gating_count=0,
                expected=2,
                reported=2,
                degraded=["adversarial"],
            )
            write_review_json(
                root / "r5.json",
                task="t",
                run="r5",
                started_at="2026-12-25T10:40:01Z",
                finished_at="2026-12-25T10:45:00.000000001Z",
                gate_passed=True,
                gating_count=0,
            )
            write_review_json(
                root / "r6.json",
                task="t",
                run="r6",
                started_at="2026-12-25T10:50:01Z",
                finished_at="2026-12-25T10:51:00Z",
                gate_passed=True,
                gating_count=0,
            )

            events_path = root / "events.jsonl"
            write_jsonl(
                events_path,
                [
                    {"v": 1, "goal": "g1", "event": "commitment", "at": "2026-12-25T10:00:00Z", "pair": 1, "arm": "B", "target_branch": "main"},
                    {"v": 1, "goal": "g1", "event": "review_start", "at": "2026-12-25T10:01:00Z", "round": 1, "base": BASE_A, "head": HEAD_1, "task": "t", "run": "r1"},
                    {"v": 1, "goal": "g1", "event": "review_start", "at": "2026-12-25T10:10:00Z", "round": 2, "base": BASE_A, "head": HEAD_1, "task": "t", "run": "r2"},
                    {"v": 1, "goal": "g1", "event": "review_end", "at": "2026-12-25T10:12:00Z", "round": 2, "rc": 0, "report_file": "missing.json"},
                    {"v": 1, "goal": "g1", "event": "review_start", "at": "2026-12-25T10:20:00Z", "round": 3, "base": BASE_A, "head": HEAD_1, "task": "t", "run": "r3"},
                    {"v": 1, "goal": "g1", "event": "review_end", "at": "2026-12-25T10:22:00Z", "round": 3, "rc": 0, "report_file": "r3.json"},
                    {"v": 1, "goal": "g1", "event": "review_start", "at": "2026-12-25T10:30:00Z", "round": 4, "base": BASE_A, "head": HEAD_1, "task": "t", "run": "r4"},
                    {"v": 1, "goal": "g1", "event": "review_end", "at": "2026-12-25T10:32:00Z", "round": 4, "rc": 0, "report_file": "r4.json"},
                    {"v": 1, "goal": "g1", "event": "review_start", "at": "2026-12-25T10:40:00Z", "round": 5, "base": BASE_A, "head": HEAD_1, "task": "t", "run": "r5"},
                    {"v": 1, "goal": "g1", "event": "review_end", "at": "2026-12-25T10:45:00.000000000Z", "round": 5, "rc": 0, "report_file": "r5.json"},
                    {"v": 1, "goal": "g1", "event": "review_start", "at": "2026-12-25T10:50:00Z", "round": 6, "base": BASE_A, "head": HEAD_1, "task": "t", "run": "r6"},
                    {"v": 1, "goal": "g1", "event": "review_end", "at": "2026-12-25T10:52:00Z", "round": 6, "rc": 2, "report_file": "r6.json"},
                ],
            )
            proc = run_cli("report", str(events_path), cwd=root)
            self.assertEqual(proc.returncode, 0, proc.stderr)
            reviews = {r["round"]: r for r in json.loads(proc.stdout)["goals"][0]["reviews"]}
            self.assertEqual(reviews[1]["verdict"], "unfinished")
            self.assertIsNone(reviews[1]["duration_ms"])
            self.assertEqual(reviews[2]["verdict"], "unconfirmed")
            self.assertIn("artifact_missing", reviews[2]["issues"])
            self.assertEqual(reviews[3]["verdict"], "unconfirmed")
            self.assertIn("sources_incomplete", reviews[3]["issues"])
            self.assertEqual(reviews[4]["verdict"], "degraded")
            self.assertIn("sources_degraded", reviews[4]["issues"])
            self.assertEqual(reviews[5]["verdict"], "unconfirmed")
            self.assertIn("stats_outside_run_window", reviews[5]["issues"])
            self.assertEqual(reviews[6]["verdict"], "error")
            self.assertIn("review_rc_error", reviews[6]["issues"])

    def test_duplicate_task_run_across_different_sha_cannot_confirm_either_round(self):
        with tempfile.TemporaryDirectory(prefix="check-order-") as td:
            root = Path(td)
            write_review_json(
                root / "r1.json",
                task="dup-task",
                run="01-initial",
                started_at="2026-12-25T10:00:01Z",
                finished_at="2026-12-25T10:01:00Z",
                gate_passed=True,
                gating_count=0,
            )
            write_review_json(
                root / "r2.json",
                task="dup-task",
                run="01-initial",
                started_at="2026-12-25T10:10:01Z",
                finished_at="2026-12-25T10:11:00Z",
                gate_passed=True,
                gating_count=0,
            )
            events_path = root / "events.jsonl"
            write_jsonl(
                events_path,
                [
                    {"v": 1, "goal": "g1", "event": "commitment", "at": "2026-12-25T09:55:00Z", "pair": 1, "arm": "B", "target_branch": "main"},
                    {"v": 1, "goal": "g1", "event": "review_start", "at": "2026-12-25T10:00:00Z", "round": 1, "base": BASE_A, "head": HEAD_1, "task": "dup-task", "run": "01-initial"},
                    {"v": 1, "goal": "g1", "event": "review_end", "at": "2026-12-25T10:02:00Z", "round": 1, "rc": 0, "report_file": "r1.json"},
                    {"v": 1, "goal": "g1", "event": "review_start", "at": "2026-12-25T10:10:00Z", "round": 2, "base": BASE_A, "head": HEAD_2, "task": "dup-task", "run": "01-initial"},
                    {"v": 1, "goal": "g1", "event": "review_end", "at": "2026-12-25T10:12:00Z", "round": 2, "rc": 0, "report_file": "r2.json"},
                ],
            )
            proc = run_cli("report", str(events_path), cwd=root)
            self.assertEqual(proc.returncode, 0, proc.stderr)
            reviews = json.loads(proc.stdout)["goals"][0]["reviews"]
            for rev in reviews:
                self.assertEqual(rev["verdict"], "unconfirmed")
                self.assertIn("duplicate_task_run", rev["issues"])

    def test_unknown_version_identity_conflict_unsafe_artifacts_exit_codes_and_no_leakage(self):
        with tempfile.TemporaryDirectory(prefix="check-order-") as td:
            root = Path(td)
            sentinel = "CANARY_SECRET_BODY_991122"

            # Unknown version -> rc=1
            p_ver = root / "ver.jsonl"
            write_jsonl(p_ver, [{"v": 2, "goal": "g1", "event": "commitment", "at": "2026-12-25T10:00:00Z", "pair": 1, "arm": "A", "target_branch": "main"}])
            self.assertEqual(run_cli("report", str(p_ver), cwd=root).returncode, 1)

            # Identity conflict: two goals in same (pair=1, arm=A) -> rc=1
            p_pair = root / "pair_conflict.jsonl"
            write_jsonl(
                p_pair,
                [
                    {"v": 1, "goal": "g1", "event": "commitment", "at": "2026-12-25T10:00:00Z", "pair": 1, "arm": "A", "target_branch": "main"},
                    {"v": 1, "goal": "g2", "event": "commitment", "at": "2026-12-25T10:05:00Z", "pair": 1, "arm": "A", "target_branch": "main"},
                ],
            )
            self.assertEqual(run_cli("report", str(p_pair), cwd=root).returncode, 1)

            # Unsafe artifact names (../, absolute path) -> rc=1 and no absolute path leak
            for bad_name in ("../escape.json", "/etc/passwd", "sub/file.json"):
                p_bad = root / "unsafe.jsonl"
                write_jsonl(
                    p_bad,
                    [
                        {"v": 1, "goal": "g1", "event": "review_start", "at": "2026-12-25T10:00:00Z", "round": 1, "base": BASE_A, "head": HEAD_1, "task": "t", "run": "r"},
                        {"v": 1, "goal": "g1", "event": "review_end", "at": "2026-12-25T10:01:00Z", "round": 1, "rc": 0, "report_file": bad_name},
                    ],
                )
                proc = run_cli("report", str(p_bad), cwd=root)
                self.assertEqual(proc.returncode, 1, bad_name)
                self.assertNotIn(str(root), proc.stdout + proc.stderr)

            # Symlink artifact -> rc=1 and never read
            outside = root / "secret.txt"
            outside.write_text(sentinel, encoding="utf-8")
            link = root / "sym.json"
            link.symlink_to(outside)
            p_sym = root / "sym.jsonl"
            write_jsonl(
                p_sym,
                [
                    {"v": 1, "goal": "g1", "event": "review_start", "at": "2026-12-25T10:00:00Z", "round": 1, "base": BASE_A, "head": HEAD_1, "task": "t", "run": "r"},
                    {"v": 1, "goal": "g1", "event": "review_end", "at": "2026-12-25T10:01:00Z", "round": 1, "rc": 0, "report_file": "sym.json"},
                ],
            )
            proc_sym = run_cli("report", str(p_sym), cwd=root)
            self.assertEqual(proc_sym.returncode, 1)
            self.assertNotIn(sentinel, proc_sym.stdout + proc_sym.stderr)
            self.assertNotIn(str(root), proc_sym.stdout + proc_sym.stderr)

            # Valid review JSON & pre-mr log with sensitive canary text -> zero leakage in report JSON or stderr
            write_review_json(
                root / "clean.json",
                task="t-clean",
                run="r-clean",
                started_at="2026-12-25T10:00:01Z",
                finished_at="2026-12-25T10:01:00Z",
                gate_passed=True,
                gating_count=0,
                extra={
                    "scope": {"task": "t-clean", "run": "r-clean", "scope_path": f"{root}/scope.md"},
                    "findings": [{"title": sentinel, "body": sentinel, "fix": sentinel}],
                },
            )
            write_pre_mr_log(
                root / "clean.log",
                head=HEAD_1,
                base=BASE_A,
                passed=True,
                extra_lines=[f"secret command output: {sentinel}", f"cwd={root}"],
            )
            p_clean = root / "clean.jsonl"
            write_jsonl(
                p_clean,
                [
                    {"v": 1, "goal": "g1", "event": "commitment", "at": "2026-12-25T09:50:00Z", "pair": 1, "arm": "B", "target_branch": "main"},
                    {"v": 1, "goal": "g1", "event": "review_start", "at": "2026-12-25T10:00:00Z", "round": 1, "base": BASE_A, "head": HEAD_1, "task": "t-clean", "run": "r-clean"},
                    {"v": 1, "goal": "g1", "event": "review_end", "at": "2026-12-25T10:02:00Z", "round": 1, "rc": 0, "report_file": "clean.json"},
                    {"v": 1, "goal": "g1", "event": "pre_start", "at": "2026-12-25T10:03:00Z", "round": 1, "attempt": 1, "base": BASE_A, "head": HEAD_1},
                    {"v": 1, "goal": "g1", "event": "pre_end", "at": "2026-12-25T10:10:00Z", "attempt": 1, "rc": 0, "log_file": "clean.log"},
                ],
            )
            proc_clean = run_cli("report", str(p_clean), cwd=root)
            self.assertEqual(proc_clean.returncode, 0, proc_clean.stderr)
            self.assertNotIn(sentinel, proc_clean.stdout + proc_clean.stderr)
            self.assertNotIn(str(root), proc_clean.stdout + proc_clean.stderr)

            # CLI arg error -> rc=2; missing journal -> rc=1
            self.assertEqual(run_cli("report", cwd=root).returncode, 2)
            self.assertEqual(run_cli("stamp", "unknown_event", "--goal", "g1", cwd=root).returncode, 2)
            self.assertEqual(run_cli("report", str(root / "does-not-exist.jsonl"), cwd=root).returncode, 1)


def _add_clean_delivered_goal(
    root: Path,
    events: list[dict[str, object]],
    *,
    goal: str,
    pair: int,
    arm: str,
    lead_minutes: int,
    with_rejection: bool = False,
    editable_delay_sec: float = 20.0,
    with_7d_quality: bool = True,
    missed_7d: int | None = 0,
    pre_mr_first_defects: int = 0,
    pre_mr_after_pass_defects: int = 0,
    delivered: bool = True,
    owner_wait_ms: int | None = 60_000,
    base: str = BASE_A,
    head1: str = HEAD_1,
    head2: str = HEAD_2,
    merge_sha: str = MERGE_1,
) -> None:
    """Build a valid synthetic goal timeline for pair/summary tests."""
    # Start commitment at 2026-12-25T10:00:00Z; delivery at 10:00 + lead_minutes.
    events.append(
        {"v": 1, "goal": goal, "event": "commitment", "at": "2026-12-25T10:00:00Z", "pair": pair, "arm": arm, "target_branch": "main"}
    )
    if with_rejection:
        # Round 1: fail 10:05..10:10
        events.append({"v": 1, "goal": goal, "event": "review_start", "at": "2026-12-25T10:05:00Z", "round": 1, "base": base, "head": head1, "task": f"t-{goal}", "run": "01"})
        r1_file = f"{goal}-r1.json"
        write_review_json(
            root / r1_file,
            task=f"t-{goal}",
            run="01",
            started_at="2026-12-25T10:05:00Z",
            finished_at="2026-12-25T10:10:00Z",
            gate_passed=False,
            gating_count=1,
        )
        events.append({"v": 1, "goal": goal, "event": "review_end", "at": "2026-12-25T10:10:05Z", "round": 1, "rc": 1, "report_file": r1_file})
        if arm == "A":
            events.append({"v": 1, "goal": goal, "event": "pre_start", "at": "2026-12-25T10:05:00Z", "round": 1, "attempt": 1, "base": base, "head": head1})
            p1_file = f"{goal}-p1.log"
            write_pre_mr_log(root / p1_file, head=head1, base=base, passed=True)
            events.append({"v": 1, "goal": goal, "event": "pre_end", "at": "2026-12-25T10:22:00Z", "attempt": 1, "rc": 0, "log_file": p1_file})
            events.append({"v": 1, "goal": goal, "event": "editable", "at": "2026-12-25T10:22:00Z", "round": 1, "pre_runs": 1})
            events.append({"v": 1, "goal": goal, "event": "first_edit", "at": "2026-12-25T10:25:00Z", "round": 1})
            pass_round = 2
            pass_att = 2
        else:
            whole_sec = int(editable_delay_sec)
            ms_part = round((editable_delay_sec - whole_sec) * 1000)
            ed_min = 10 + whole_sec // 60
            ed_sec = whole_sec % 60
            ed_ts = f"2026-12-25T10:{ed_min:02d}:{ed_sec:02d}.{ms_part:03d}Z"
            events.append({"v": 1, "goal": goal, "event": "editable", "at": ed_ts, "round": 1, "pre_runs": 0})
            events.append({"v": 1, "goal": goal, "event": "first_edit", "at": "2026-12-25T10:11:30Z", "round": 1})
            pass_round = 2
            pass_att = 1
        final_head = head2
    else:
        pass_round = 1
        pass_att = 1
        final_head = head1

    # Passing review + pre-mr well before delivery
    events.append({"v": 1, "goal": goal, "event": "review_start", "at": "2026-12-25T10:30:00Z", "round": pass_round, "base": base, "head": final_head, "task": f"t-{goal}", "run": f"0{pass_round}"})
    rp_file = f"{goal}-r{pass_round}.json"
    write_review_json(
        root / rp_file,
        task=f"t-{goal}",
        run=f"0{pass_round}",
        started_at="2026-12-25T10:30:00Z",
        finished_at="2026-12-25T10:35:00Z",
        gate_passed=True,
        gating_count=0,
    )
    events.append({"v": 1, "goal": goal, "event": "review_end", "at": "2026-12-25T10:35:05Z", "round": pass_round, "rc": 0, "report_file": rp_file})
    pre_start_at = "2026-12-25T10:30:00Z" if arm == "A" else "2026-12-25T10:35:10Z"
    pre_end_at = "2026-12-25T10:47:00Z" if arm == "A" else "2026-12-25T10:52:10Z"
    events.append({"v": 1, "goal": goal, "event": "pre_start", "at": pre_start_at, "round": pass_round, "attempt": pass_att, "base": base, "head": final_head})
    pp_file = f"{goal}-p{pass_att}.log"
    write_pre_mr_log(root / pp_file, head=final_head, base=base, passed=True)
    events.append({"v": 1, "goal": goal, "event": "pre_end", "at": pre_end_at, "attempt": pass_att, "rc": 0, "log_file": pp_file})

    if delivered:
        del_hour = 10 + lead_minutes // 60
        del_min = lead_minutes % 60
        del_ts = f"2026-12-25T{del_hour:02d}:{del_min:02d}:00Z"
        events.append({"v": 1, "goal": goal, "event": "delivered", "at": del_ts, "base": base, "head": final_head, "merge_sha": merge_sha, "owner_wait_ms": owner_wait_ms})
        if with_7d_quality:
            q_ts = f"2027-01-01T{del_hour:02d}:{del_min:02d}:00Z"
            events.append(
                {
                    "v": 1,
                    "goal": goal,
                    "event": "quality",
                    "at": q_ts,
                    "pre_mr_first_defects": pre_mr_first_defects,
                    "pre_mr_after_review_pass_defects": pre_mr_after_pass_defects,
                    "missed_7d": missed_7d,
                    "missed_major": False,
                    "missed_critical": False,
                    "data_loss": False,
                    "duplicate_action": False,
                }
            )


class CheckOrderTask2Tests(unittest.TestCase):
    def test_criterion_2_blocking_reaction_and_no_double_counting_and_60s_boundary(self):
        with tempfile.TemporaryDirectory(prefix="check-order-") as td:
            root = Path(td)
            # Arm A exact Criterion 2 numbers: review 10:00-10:05, pre-mr 10:00-10:17, editable 10:17, first_edit 10:20
            write_review_json(
                root / "a-r1.json",
                task="t-a",
                run="01",
                started_at="2026-12-25T10:00:00Z",
                finished_at="2026-12-25T10:05:00Z",
                gate_passed=False,
                gating_count=2,
            )
            write_pre_mr_log(root / "a-p1.log", head=HEAD_1, base=BASE_A, passed=True)
            # Arm B exact Criterion 2 numbers + 59.999s vs 60.000s boundaries
            for rnd, fn in ((1, "b-r1.json"), (2, "b-r2.json"), (3, "b-r3.json")):
                h = HEAD_1 if rnd == 1 else HEAD_2
                start_h = 10 + (rnd - 1)
                write_review_json(
                    root / fn,
                    task="t-b",
                    run=f"0{rnd}",
                    started_at=f"2026-12-25T{start_h:02d}:00:00Z",
                    finished_at=f"2026-12-25T{start_h:02d}:05:00Z",
                    gate_passed=False,
                    gating_count=1,
                )
            events_path = root / "events.jsonl"
            write_jsonl(
                events_path,
                [
                    {"v": 1, "goal": "gA", "event": "commitment", "at": "2026-12-25T09:50:00Z", "pair": 1, "arm": "A", "target_branch": "main"},
                    {"v": 1, "goal": "gA", "event": "review_start", "at": "2026-12-25T10:00:00Z", "round": 1, "base": BASE_A, "head": HEAD_1, "task": "t-a", "run": "01"},
                    {"v": 1, "goal": "gA", "event": "review_end", "at": "2026-12-25T10:05:02Z", "round": 1, "rc": 1, "report_file": "a-r1.json"},
                    {"v": 1, "goal": "gA", "event": "pre_start", "at": "2026-12-25T10:00:00Z", "round": 1, "attempt": 1, "base": BASE_A, "head": HEAD_1},
                    {"v": 1, "goal": "gA", "event": "pre_end", "at": "2026-12-25T10:17:00Z", "attempt": 1, "rc": 0, "log_file": "a-p1.log"},
                    {"v": 1, "goal": "gA", "event": "editable", "at": "2026-12-25T10:17:00Z", "round": 1, "pre_runs": 1},
                    {"v": 1, "goal": "gA", "event": "first_edit", "at": "2026-12-25T10:20:00Z", "round": 1},
                    # Arm B with three rejections: 20s (pass), 59.999s (pass), 60.000s (fail)
                    {"v": 1, "goal": "gB", "event": "commitment", "at": "2026-12-25T09:50:00Z", "pair": 1, "arm": "B", "target_branch": "main"},
                    {"v": 1, "goal": "gB", "event": "review_start", "at": "2026-12-25T10:00:00Z", "round": 1, "base": BASE_A, "head": HEAD_1, "task": "t-b", "run": "01"},
                    {"v": 1, "goal": "gB", "event": "review_end", "at": "2026-12-25T10:05:05Z", "round": 1, "rc": 1, "report_file": "b-r1.json"},
                    {"v": 1, "goal": "gB", "event": "editable", "at": "2026-12-25T10:05:20Z", "round": 1, "pre_runs": 0},
                    {"v": 1, "goal": "gB", "event": "first_edit", "at": "2026-12-25T10:05:25Z", "round": 1},
                    {"v": 1, "goal": "gB", "event": "review_start", "at": "2026-12-25T11:00:00Z", "round": 2, "base": BASE_A, "head": HEAD_2, "task": "t-b", "run": "02"},
                    {"v": 1, "goal": "gB", "event": "review_end", "at": "2026-12-25T11:05:05Z", "round": 2, "rc": 1, "report_file": "b-r2.json"},
                    {"v": 1, "goal": "gB", "event": "editable", "at": "2026-12-25T11:05:59.999Z", "round": 2, "pre_runs": 0},
                    {"v": 1, "goal": "gB", "event": "review_start", "at": "2026-12-25T12:00:00Z", "round": 3, "base": BASE_A, "head": HEAD_2, "task": "t-b", "run": "03"},
                    {"v": 1, "goal": "gB", "event": "review_end", "at": "2026-12-25T12:05:05Z", "round": 3, "rc": 1, "report_file": "b-r3.json"},
                    {"v": 1, "goal": "gB", "event": "editable", "at": "2026-12-25T12:06:00.000Z", "round": 3, "pre_runs": 0},
                ],
            )
            proc = run_cli("report", str(events_path), cwd=root)
            self.assertEqual(proc.returncode, 0, proc.stderr)
            report = json.loads(proc.stdout)
            goals = {g["goal"]: g for g in report["goals"]}

            ga = goals["gA"]
            self.assertEqual(ga["check_costs"]["review_duration_sum_ms"], 300_000)
            self.assertEqual(ga["check_costs"]["pre_mr_duration_sum_ms"], 1_020_000)
            self.assertEqual(ga["check_costs"]["calendar_check_union_ms"], 1_020_000)
            rej_a = ga["rejections"][0]
            self.assertEqual(rej_a["pre_mr_blocking_ms"], 720_000)
            self.assertEqual(rej_a["editable_delay_ms"], 720_000)
            self.assertEqual(rej_a["first_edit_delay_ms"], 900_000)
            self.assertEqual(rej_a["notification_wait_ms"], 2_000)
            self.assertFalse(rej_a["under_60s"])

            gb = goals["gB"]
            rejs_b = {r["round"]: r for r in gb["rejections"]}
            self.assertEqual(rejs_b[1]["pre_mr_blocking_ms"], 0)
            self.assertEqual(rejs_b[1]["editable_delay_ms"], 20_000)
            self.assertEqual(rejs_b[1]["first_edit_delay_ms"], 25_000)
            self.assertTrue(rejs_b[1]["under_60s"])
            self.assertEqual(rejs_b[2]["editable_delay_ms"], 59_999)
            self.assertTrue(rejs_b[2]["under_60s"])
            self.assertEqual(rejs_b[3]["editable_delay_ms"], 60_000)
            self.assertFalse(rejs_b[3]["under_60s"])
            self.assertFalse(report["summary"]["rejection_latency_by_arm"]["B"]["all_under_60s"])

    def test_criterion_4_three_synthetic_pairs_medians_20pct_and_incomplete_pair_no_fake_savings(self):
        with tempfile.TemporaryDirectory(prefix="check-order-") as td:
            root = Path(td)
            events: list[dict[str, object]] = []
            # A = 100, 120, 160 min; B = 80, 96, 155 min
            _add_clean_delivered_goal(root, events, goal="p1A", pair=1, arm="A", lead_minutes=100, with_rejection=True)
            _add_clean_delivered_goal(root, events, goal="p1B", pair=1, arm="B", lead_minutes=80, with_rejection=True, editable_delay_sec=20.0)
            _add_clean_delivered_goal(root, events, goal="p2A", pair=2, arm="A", lead_minutes=120, with_rejection=False)
            _add_clean_delivered_goal(root, events, goal="p2B", pair=2, arm="B", lead_minutes=96, with_rejection=False)
            _add_clean_delivered_goal(root, events, goal="p3A", pair=3, arm="A", lead_minutes=160, with_rejection=False)
            _add_clean_delivered_goal(root, events, goal="p3B", pair=3, arm="B", lead_minutes=155, with_rejection=False, missed_7d=1)

            j1 = root / "part1.jsonl"
            j2 = root / "part2.jsonl"
            write_jsonl(j1, events[: len(events) // 2])
            write_jsonl(j2, events[len(events) // 2 :])

            proc1 = run_cli("report", str(j1), str(j2), cwd=root)
            proc2 = run_cli("report", str(j2), str(j1), cwd=root)
            self.assertEqual(proc1.returncode, 0, proc1.stderr)
            self.assertEqual(proc1.stdout, proc2.stdout)

            rep = json.loads(proc1.stdout)
            summ = rep["summary"]
            self.assertEqual(summ["pair_count_complete"], 3)
            self.assertEqual(summ["median_lead_time_a_ms"], 120 * 60_000)
            self.assertEqual(summ["median_lead_time_b_ms"], 96 * 60_000)
            self.assertAlmostEqual(summ["lead_time_reduction_pct"], 20.0, places=4)
            self.assertAlmostEqual(summ["lead_time_reduction_ratio"], 0.2, places=6)
            self.assertEqual(summ["quality_summary"]["total_missed_7d"], 1)
            self.assertFalse(summ["quality_summary"]["stop_triggered"])
            self.assertEqual(summ["evaluation"]["status"], "criteria_met_for_owner_review")
            self.assertTrue(summ["evaluation"]["recommendation_owner_decision_required"])
            self.assertFalse(rep["delivery_permission_granted"])
            # First-pass counts tracked separately
            self.assertEqual(summ["first_pass_by_arm"]["A"]["clean_first_pass_count"], 2)
            self.assertEqual(summ["first_pass_by_arm"]["B"]["clean_first_pass_count"], 2)

            # Now drop delivery of pair 3 arm B -> incomplete pair MUST NOT report fake 20% savings!
            events_inc = [e for e in events if not (e["goal"] == "p3B" and e["event"] in ("delivered", "quality"))]
            j_inc = root / "inc.jsonl"
            write_jsonl(j_inc, events_inc)
            proc_inc = run_cli("report", str(j_inc), cwd=root)
            self.assertEqual(proc_inc.returncode, 0, proc_inc.stderr)
            rep_inc = json.loads(proc_inc.stdout)
            self.assertEqual(rep_inc["summary"]["pair_count_complete"], 2)
            self.assertIsNone(rep_inc["summary"]["lead_time_reduction_pct"])
            self.assertIsNone(rep_inc["summary"]["median_lead_time_a_ms"])
            self.assertEqual(rep_inc["summary"]["evaluation"]["status"], "insufficient_data")

    def test_second_pre_start_after_rejection_90s_union_and_missing_journal_vs_confirmed_zero(self):
        with tempfile.TemporaryDirectory(prefix="check-order-") as td:
            root = Path(td)
            # Example from plan: relative to V=10:05:00, intervals [-10s, 30s) and [20s, 90s) with editable=90s -> 90s union (not 30, not 100)
            write_review_json(
                root / "r1.json",
                task="t-90",
                run="01",
                started_at="2026-12-25T10:00:00Z",
                finished_at="2026-12-25T10:05:00Z",
                gate_passed=False,
                gating_count=1,
            )
            write_pre_mr_log(root / "p1.log", head=HEAD_1, base=BASE_A, passed=True)
            write_pre_mr_log(root / "p2.log", head=HEAD_1, base=BASE_A, passed=True)
            events_path = root / "events.jsonl"
            write_jsonl(
                events_path,
                [
                    {"v": 1, "goal": "g90", "event": "commitment", "at": "2026-12-25T09:50:00Z", "pair": 1, "arm": "A", "target_branch": "main"},
                    {"v": 1, "goal": "g90", "event": "review_start", "at": "2026-12-25T10:00:00Z", "round": 1, "base": BASE_A, "head": HEAD_1, "task": "t-90", "run": "01"},
                    {"v": 1, "goal": "g90", "event": "review_end", "at": "2026-12-25T10:05:01Z", "round": 1, "rc": 1, "report_file": "r1.json"},
                    {"v": 1, "goal": "g90", "event": "pre_start", "at": "2026-12-25T10:04:50Z", "round": 1, "attempt": 1, "base": BASE_A, "head": HEAD_1},
                    {"v": 1, "goal": "g90", "event": "pre_end", "at": "2026-12-25T10:05:30Z", "attempt": 1, "rc": 0, "log_file": "p1.log"},
                    {"v": 1, "goal": "g90", "event": "pre_start", "at": "2026-12-25T10:05:20Z", "round": 1, "attempt": 2, "base": BASE_A, "head": HEAD_1},
                    {"v": 1, "goal": "g90", "event": "pre_end", "at": "2026-12-25T10:06:30Z", "attempt": 2, "rc": 0, "log_file": "p2.log"},
                    {"v": 1, "goal": "g90", "event": "editable", "at": "2026-12-25T10:06:30Z", "round": 1, "pre_runs": 2},
                ],
            )
            proc = run_cli("report", str(events_path), cwd=root)
            self.assertEqual(proc.returncode, 0, proc.stderr)
            rej = json.loads(proc.stdout)["goals"][0]["rejections"][0]
            self.assertEqual(rej["pre_mr_blocking_ms"], 90_000)
            self.assertIn("pre_mr_started_after_verdict_before_editable", rej["issues"])

            # Missing checks journal: editable claims pre_runs=1, but 0 pre_start recorded -> blocking MUST be None (not 0)
            miss_path = root / "miss.jsonl"
            write_jsonl(
                miss_path,
                [
                    {"v": 1, "goal": "gMiss", "event": "commitment", "at": "2026-12-25T09:50:00Z", "pair": 1, "arm": "B", "target_branch": "main"},
                    {"v": 1, "goal": "gMiss", "event": "review_start", "at": "2026-12-25T10:00:00Z", "round": 1, "base": BASE_A, "head": HEAD_1, "task": "t-90", "run": "01"},
                    {"v": 1, "goal": "gMiss", "event": "review_end", "at": "2026-12-25T10:05:01Z", "round": 1, "rc": 1, "report_file": "r1.json"},
                    {"v": 1, "goal": "gMiss", "event": "editable", "at": "2026-12-25T10:05:20Z", "round": 1, "pre_runs": 1},
                ],
            )
            proc_miss = run_cli("report", str(miss_path), cwd=root)
            self.assertEqual(proc_miss.returncode, 0, proc_miss.stderr)
            rej_miss = json.loads(proc_miss.stdout)["goals"][0]["rejections"][0]
            self.assertIsNone(rej_miss["pre_mr_blocking_ms"])
            self.assertIsNone(rej_miss["under_60s"])
            self.assertIn("pre_runs_mismatch", rej_miss["issues"])

            # Contradiction: first_edit before editable or editable before review_end cannot claim under_60s=True
            contra_path = root / "contra.jsonl"
            write_jsonl(
                contra_path,
                [
                    {"v": 1, "goal": "gContra", "event": "commitment", "at": "2026-12-25T09:50:00Z", "pair": 1, "arm": "B", "target_branch": "main"},
                    {"v": 1, "goal": "gContra", "event": "review_start", "at": "2026-12-25T10:00:00Z", "round": 1, "base": BASE_A, "head": HEAD_1, "task": "t-90", "run": "01"},
                    {"v": 1, "goal": "gContra", "event": "review_end", "at": "2026-12-25T10:05:10Z", "round": 1, "rc": 1, "report_file": "r1.json"},
                    {"v": 1, "goal": "gContra", "event": "editable", "at": "2026-12-25T10:05:20Z", "round": 1, "pre_runs": 0},
                    {"v": 1, "goal": "gContra", "event": "first_edit", "at": "2026-12-25T10:05:15Z", "round": 1},
                ],
            )
            proc_c = run_cli("report", str(contra_path), cwd=root)
            self.assertEqual(proc_c.returncode, 0, proc_c.stderr)
            rej_c = json.loads(proc_c.stdout)["goals"][0]["rejections"][0]
            self.assertTrue(rej_c["contradiction"])
            self.assertFalse(rej_c["under_60s"])
            self.assertIn("first_edit_before_editable", rej_c["issues"])

    def test_delivery_evidence_fail_after_pass_head_change_post_delivery_and_stop_signal_persistence(self):
        with tempfile.TemporaryDirectory(prefix="check-order-") as td:
            root = Path(td)
            # Goal 1: pass on HEAD_1 then FAIL on same HEAD_1 -> old pass cannot validate delivery
            write_review_json(root / "g1-r1.json", task="t1", run="01", started_at="2026-12-25T10:01:00Z", finished_at="2026-12-25T10:05:00Z", gate_passed=True, gating_count=0)
            write_pre_mr_log(root / "g1-p1.log", head=HEAD_1, base=BASE_A, passed=True)
            write_pre_mr_log(root / "g1-p2.log", head=HEAD_1, base=BASE_A, passed=False)

            # Goal 2: pass on HEAD_1, delivered HEAD_2, plus post-delivery check on HEAD_2 -> not valid before delivery!
            write_review_json(root / "g2-r1.json", task="t2", run="01", started_at="2026-12-25T10:01:00Z", finished_at="2026-12-25T10:05:00Z", gate_passed=True, gating_count=0)
            write_pre_mr_log(root / "g2-p1.log", head=HEAD_1, base=BASE_A, passed=True)
            write_pre_mr_log(root / "g2-p2.log", head=HEAD_2, base=BASE_A, passed=True)

            events_path = root / "events.jsonl"
            write_jsonl(
                events_path,
                [
                    {"v": 1, "goal": "g1", "event": "commitment", "at": "2026-12-25T10:00:00Z", "pair": 1, "arm": "B", "target_branch": "main"},
                    {"v": 1, "goal": "g1", "event": "review_start", "at": "2026-12-25T10:01:00Z", "round": 1, "base": BASE_A, "head": HEAD_1, "task": "t1", "run": "01"},
                    {"v": 1, "goal": "g1", "event": "review_end", "at": "2026-12-25T10:05:05Z", "round": 1, "rc": 0, "report_file": "g1-r1.json"},
                    {"v": 1, "goal": "g1", "event": "pre_start", "at": "2026-12-25T10:06:00Z", "round": 1, "attempt": 1, "base": BASE_A, "head": HEAD_1},
                    {"v": 1, "goal": "g1", "event": "pre_end", "at": "2026-12-25T10:15:00Z", "attempt": 1, "rc": 0, "log_file": "g1-p1.log"},
                    {"v": 1, "goal": "g1", "event": "pre_start", "at": "2026-12-25T10:16:00Z", "round": 1, "attempt": 2, "base": BASE_A, "head": HEAD_1},
                    {"v": 1, "goal": "g1", "event": "pre_end", "at": "2026-12-25T10:25:00Z", "attempt": 2, "rc": 1, "log_file": "g1-p2.log"},
                    {"v": 1, "goal": "g1", "event": "delivered", "at": "2026-12-25T10:30:00Z", "base": BASE_A, "head": HEAD_1, "merge_sha": MERGE_1, "owner_wait_ms": None},
                    # Earlier quality sets missed_major=True before 168h; later quality after 168h has missed_major=False -> stop MUST persist!
                    {"v": 1, "goal": "g1", "event": "quality", "at": "2026-12-26T10:30:00Z", "pre_mr_first_defects": 1, "pre_mr_after_review_pass_defects": 1, "missed_7d": None, "missed_major": True, "missed_critical": False, "data_loss": False, "duplicate_action": False},
                    {"v": 1, "goal": "g1", "event": "quality", "at": "2027-01-02T10:30:00Z", "pre_mr_first_defects": 1, "pre_mr_after_review_pass_defects": 1, "missed_7d": 1, "missed_major": False, "missed_critical": False, "data_loss": False, "duplicate_action": False},
                    # Goal 2: HEAD change + post-delivery pre-mr + incomplete 7d window (< 168h)
                    {"v": 1, "goal": "g2", "event": "commitment", "at": "2026-12-25T10:00:00Z", "pair": 2, "arm": "B", "target_branch": "main"},
                    {"v": 1, "goal": "g2", "event": "review_start", "at": "2026-12-25T10:01:00Z", "round": 1, "base": BASE_A, "head": HEAD_1, "task": "t2", "run": "01"},
                    {"v": 1, "goal": "g2", "event": "review_end", "at": "2026-12-25T10:05:05Z", "round": 1, "rc": 0, "report_file": "g2-r1.json"},
                    {"v": 1, "goal": "g2", "event": "pre_start", "at": "2026-12-25T10:06:00Z", "round": 1, "attempt": 1, "base": BASE_A, "head": HEAD_1},
                    {"v": 1, "goal": "g2", "event": "pre_end", "at": "2026-12-25T10:15:00Z", "attempt": 1, "rc": 0, "log_file": "g2-p1.log"},
                    {"v": 1, "goal": "g2", "event": "delivered", "at": "2026-12-25T10:30:00Z", "base": BASE_A, "head": HEAD_2, "merge_sha": MERGE_1, "owner_wait_ms": None},
                    {"v": 1, "goal": "g2", "event": "pre_start", "at": "2026-12-25T10:31:00Z", "round": 1, "attempt": 2, "base": BASE_A, "head": HEAD_2},
                    {"v": 1, "goal": "g2", "event": "pre_end", "at": "2026-12-25T10:40:00Z", "attempt": 2, "rc": 0, "log_file": "g2-p2.log"},
                    # Checked 1 second BEFORE 168h -> window NOT complete!
                    {"v": 1, "goal": "g2", "event": "quality", "at": "2027-01-01T10:29:59Z", "pre_mr_first_defects": 0, "pre_mr_after_review_pass_defects": 0, "missed_7d": 0, "missed_major": False, "missed_critical": False, "data_loss": False, "duplicate_action": False},
                ],
            )
            proc = run_cli("report", str(events_path), cwd=root)
            self.assertEqual(proc.returncode, 0, proc.stderr)
            rep = json.loads(proc.stdout)
            goals = {g["goal"]: g for g in rep["goals"]}

            self.assertTrue(goals["g1"]["delivered"])
            self.assertFalse(goals["g1"]["delivery_evidence_complete"])
            self.assertIn("delivery_pre_mr_not_passed", goals["g1"]["delivery_evidence_issues"])
            self.assertTrue(goals["g1"]["quality"]["stop_triggered"])
            self.assertTrue(goals["g1"]["quality"]["stop_signals"]["missed_major"])
            self.assertTrue(goals["g1"]["quality"]["window_7d_complete"])
            self.assertEqual(goals["g1"]["quality"]["pre_mr_after_review_pass_defects"], 1)

            self.assertTrue(goals["g2"]["delivered"])
            self.assertFalse(goals["g2"]["delivery_evidence_complete"])
            self.assertIn("delivery_review_revision_mismatch", goals["g2"]["delivery_evidence_issues"])
            self.assertIn("delivery_pre_mr_revision_mismatch", goals["g2"]["delivery_evidence_issues"])
            self.assertEqual(len(goals["g2"]["post_delivery_evidence"]["pre_mr_attempts"]), 1)
            self.assertFalse(goals["g2"]["quality"]["window_7d_complete"])

            self.assertTrue(rep["summary"]["quality_summary"]["stop_triggered"])
            self.assertEqual(rep["summary"]["evaluation"]["status"], "stop_triggered")

    def test_no_rejections_gives_null_under_60s_and_cannot_claim_latency_goal(self):
        with tempfile.TemporaryDirectory(prefix="check-order-") as td:
            root = Path(td)
            events: list[dict[str, object]] = []
            _add_clean_delivered_goal(root, events, goal="p1A", pair=1, arm="A", lead_minutes=100, with_rejection=False)
            _add_clean_delivered_goal(root, events, goal="p1B", pair=1, arm="B", lead_minutes=80, with_rejection=False)
            _add_clean_delivered_goal(root, events, goal="p2A", pair=2, arm="A", lead_minutes=120, with_rejection=False)
            _add_clean_delivered_goal(root, events, goal="p2B", pair=2, arm="B", lead_minutes=96, with_rejection=False)
            _add_clean_delivered_goal(root, events, goal="p3A", pair=3, arm="A", lead_minutes=160, with_rejection=False)
            _add_clean_delivered_goal(root, events, goal="p3B", pair=3, arm="B", lead_minutes=155, with_rejection=False)
            j = root / "all_clean.jsonl"
            write_jsonl(j, events)
            proc = run_cli("report", str(j), cwd=root)
            self.assertEqual(proc.returncode, 0, proc.stderr)
            rep = json.loads(proc.stdout)
            self.assertIsNone(rep["summary"]["rejection_latency_by_arm"]["B"]["all_under_60s"])
            self.assertEqual(rep["summary"]["evaluation"]["status"], "insufficient_data")
            self.assertIn("no_measured_b_rejection", rep["summary"]["evaluation"]["blocking_reasons"])

    def test_protocol_violations_detected_for_non_overlapping_a_and_early_pre_mr_in_b(self):
        with tempfile.TemporaryDirectory(prefix="check-order-") as td:
            root = Path(td)
            # Arm A without overlap (pre-mr starts after review finished)
            write_review_json(root / "a-r1.json", task="ta", run="01", started_at="2026-12-25T10:00:00Z", finished_at="2026-12-25T10:05:00Z", gate_passed=True, gating_count=0)
            write_pre_mr_log(root / "a-p1.log", head=HEAD_1, base=BASE_A, passed=True)
            # Arm B starts pre-mr BEFORE review_end (even though after stats.finished_at)
            write_review_json(root / "b-r1.json", task="tb", run="01", started_at="2026-12-25T10:00:00Z", finished_at="2026-12-25T10:05:00Z", gate_passed=True, gating_count=0)
            write_pre_mr_log(root / "b-p1.log", head=HEAD_1, base=BASE_A, passed=True)
            j = root / "proto.jsonl"
            write_jsonl(
                j,
                [
                    {"v": 1, "goal": "gA", "event": "commitment", "at": "2026-12-25T09:55:00Z", "pair": 1, "arm": "A", "target_branch": "main"},
                    {"v": 1, "goal": "gA", "event": "review_start", "at": "2026-12-25T10:00:00Z", "round": 1, "base": BASE_A, "head": HEAD_1, "task": "ta", "run": "01"},
                    {"v": 1, "goal": "gA", "event": "review_end", "at": "2026-12-25T10:05:10Z", "round": 1, "rc": 0, "report_file": "a-r1.json"},
                    {"v": 1, "goal": "gA", "event": "pre_start", "at": "2026-12-25T10:06:00Z", "round": 1, "attempt": 1, "base": BASE_A, "head": HEAD_1},
                    {"v": 1, "goal": "gA", "event": "pre_end", "at": "2026-12-25T10:20:00Z", "attempt": 1, "rc": 0, "log_file": "a-p1.log"},
                    {"v": 1, "goal": "gB", "event": "commitment", "at": "2026-12-25T09:55:00Z", "pair": 1, "arm": "B", "target_branch": "main"},
                    {"v": 1, "goal": "gB", "event": "review_start", "at": "2026-12-25T10:00:00Z", "round": 1, "base": BASE_A, "head": HEAD_1, "task": "tb", "run": "01"},
                    {"v": 1, "goal": "gB", "event": "review_end", "at": "2026-12-25T10:05:10Z", "round": 1, "rc": 0, "report_file": "b-r1.json"},
                    {"v": 1, "goal": "gB", "event": "pre_start", "at": "2026-12-25T10:05:05Z", "round": 1, "attempt": 1, "base": BASE_A, "head": HEAD_1},
                    {"v": 1, "goal": "gB", "event": "pre_end", "at": "2026-12-25T10:20:00Z", "attempt": 1, "rc": 0, "log_file": "b-p1.log"},
                ],
            )
            proc = run_cli("report", str(j), cwd=root)
            self.assertEqual(proc.returncode, 0, proc.stderr)
            rep = json.loads(proc.stdout)
            goals = {g["goal"]: g for g in rep["goals"]}
            self.assertEqual(goals["gA"]["protocol"]["status"], "violated")
            self.assertIn("no_overlap_with_review_attempt_1", goals["gA"]["protocol"]["deviations"])
            self.assertEqual(goals["gB"]["protocol"]["status"], "violated")
            self.assertIn("pre_mr_started_before_review_pass_received_attempt_1", goals["gB"]["protocol"]["deviations"])
            self.assertIsNone(rep["summary"]["quality_summary"]["total_pre_mr_first_defects"])
            self.assertIsNone(rep["summary"]["quality_summary"]["total_missed_7d"])


class CheckOrderTask3ExampleTests(unittest.TestCase):
    def test_published_example_runs_isolated_with_private_home_and_missing_review_shows_incompleteness(self):
        example_dir = ROOT / "docs" / "experiments" / "agent-efficiency" / "check-order" / "example"
        with tempfile.TemporaryDirectory(prefix="check-order-ex-") as td:
            root = Path(td)
            private_home = root / "home"
            private_home.mkdir(mode=0o700)
            empty_path = root / "no-tools"
            empty_path.mkdir()
            work_copy = root / "example-copy"
            work_copy.mkdir()
            for name in ("events.jsonl", "review.json", "pre-mr.txt"):
                (work_copy / name).write_bytes((example_dir / name).read_bytes())

            isolated_env = {
                "PATH": str(empty_path),
                "HOME": str(private_home),
            }
            proc = run_cli("report", str(work_copy / "events.jsonl"), cwd=root, env=isolated_env)
            self.assertEqual(proc.returncode, 0, proc.stderr)
            rep = json.loads(proc.stdout)
            goal = rep["goals"][0]
            self.assertEqual(goal["goal"], "sample-a1")
            self.assertEqual(goal["reviews"][0]["verdict"], "fail")
            self.assertEqual(goal["reviews"][0]["duration_ms"], 300_000)
            self.assertEqual(goal["reviews"][0]["notification_wait_ms"], 2_000)
            self.assertEqual(goal["pre_mr_attempts"][0]["status"], "passed")
            self.assertEqual(goal["pre_mr_attempts"][0]["duration_ms"], 1_020_000)
            self.assertEqual(goal["check_costs"]["calendar_check_union_ms"], 1_020_000)
            self.assertEqual(goal["rejections"][0]["pre_mr_blocking_ms"], 720_000)
            self.assertEqual(goal["rejections"][0]["editable_delay_ms"], 720_000)
            self.assertEqual(goal["rejections"][0]["first_edit_delay_ms"], 900_000)
            self.assertFalse(goal["rejections"][0]["under_60s"])
            self.assertEqual(rep["summary"]["evaluation"]["status"], "insufficient_data")
            self.assertFalse(rep["delivery_permission_granted"])
            self.assertNotIn(str(root), proc.stdout + proc.stderr)

            # Copy without review.json -> shows incompleteness, NOT zero wait!
            (work_copy / "review.json").unlink()
            proc_missing = run_cli("report", str(work_copy / "events.jsonl"), cwd=root, env=isolated_env)
            self.assertEqual(proc_missing.returncode, 0, proc_missing.stderr)
            rep_missing = json.loads(proc_missing.stdout)
            goal_m = rep_missing["goals"][0]
            self.assertEqual(goal_m["reviews"][0]["verdict"], "unconfirmed")
            self.assertIn("artifact_missing", goal_m["reviews"][0]["issues"])
            self.assertEqual(goal_m["rejections"], [])
            self.assertEqual(goal_m["protocol"]["status"], "unconfirmed")
            self.assertIsNone(rep_missing["summary"]["rejection_latency_by_arm"]["A"]["editable_delay"]["median_ms"])
            self.assertIn("editable_without_confirmed_rejection_round_1", goal_m["issues"])


class CheckOrderReviewFixTests(unittest.TestCase):
    def test_foreign_and_out_of_window_review_drops_timing_and_cannot_create_arm_a_overlap(self):
        with tempfile.TemporaryDirectory(prefix="check-order-fix-") as td:
            root = Path(td)
            write_review_json(
                root / "foreign.json",
                task="other-task",
                run="01",
                started_at="2026-12-25T10:00:01Z",
                finished_at="2026-12-25T10:04:00Z",
                gate_passed=True,
                gating_count=0,
            )
            write_pre_mr_log(root / "p1.log", head=HEAD_1, base=BASE_A, passed=True)
            j = root / "events.jsonl"
            write_jsonl(
                j,
                [
                    {"v": 1, "goal": "gA", "event": "commitment", "at": "2026-12-25T09:50:00Z", "pair": 1, "arm": "A", "target_branch": "main"},
                    {"v": 1, "goal": "gA", "event": "review_start", "at": "2026-12-25T10:00:00Z", "round": 1, "base": BASE_A, "head": HEAD_1, "task": "real-task", "run": "01"},
                    {"v": 1, "goal": "gA", "event": "review_end", "at": "2026-12-25T10:05:00Z", "round": 1, "rc": 0, "report_file": "foreign.json"},
                    {"v": 1, "goal": "gA", "event": "pre_start", "at": "2026-12-25T10:00:00Z", "round": 1, "attempt": 1, "base": BASE_A, "head": HEAD_1},
                    {"v": 1, "goal": "gA", "event": "pre_end", "at": "2026-12-25T10:10:00Z", "attempt": 1, "rc": 0, "log_file": "p1.log"},
                ],
            )
            proc = run_cli("report", str(j), cwd=root)
            self.assertEqual(proc.returncode, 0, proc.stderr)
            goal = json.loads(proc.stdout)["goals"][0]
            self.assertIsNone(goal["reviews"][0]["duration_ms"])
            self.assertIsNone(goal["reviews"][0]["notification_wait_ms"])
            self.assertEqual(goal["check_costs"]["review_duration_sum_ms"], 0)
            self.assertEqual(goal["protocol"]["status"], "unconfirmed")
            self.assertIn("review_unconfirmed_round_1", goal["protocol"]["unconfirmed_reasons"])

    def test_arm_b_unconfirmed_earlier_review_and_arm_a_missing_review_start_and_second_attempt_masking(self):
        with tempfile.TemporaryDirectory(prefix="check-order-fix-") as td:
            root = Path(td)
            # Arm B: round 1 missing report (no linked pre-mr), round 2 passes -> must stay unconfirmed!
            write_review_json(root / "b-r2.json", task="tb", run="02", started_at="2026-12-25T10:20:00Z", finished_at="2026-12-25T10:25:00Z", gate_passed=True, gating_count=0)
            write_pre_mr_log(root / "b-p1.log", head=HEAD_2, base=BASE_A, passed=True)
            # Arm A1: review_end without review_start -> unconfirmed (NOT violated revision mismatch!)
            write_review_json(root / "a1-r1.json", task="ta1", run="01", started_at="2026-12-25T10:00:00Z", finished_at="2026-12-25T10:05:00Z", gate_passed=True, gating_count=0)
            write_pre_mr_log(root / "a1-p1.log", head=HEAD_1, base=BASE_A, passed=True)
            # Arm A2: attempt 1 overlaps review, attempt 2 starts after review -> violated (not masked!)
            write_review_json(root / "a2-r1.json", task="ta2", run="01", started_at="2026-12-25T10:00:00Z", finished_at="2026-12-25T10:05:00Z", gate_passed=True, gating_count=0)
            write_pre_mr_log(root / "a2-p1.log", head=HEAD_1, base=BASE_A, passed=True)
            write_pre_mr_log(root / "a2-p2.log", head=HEAD_1, base=BASE_A, passed=True)
            j = root / "events.jsonl"
            write_jsonl(
                j,
                [
                    {"v": 1, "goal": "gB", "event": "commitment", "at": "2026-12-25T10:00:00Z", "pair": 1, "arm": "B", "target_branch": "main"},
                    {"v": 1, "goal": "gB", "event": "review_start", "at": "2026-12-25T10:05:00Z", "round": 1, "base": BASE_A, "head": HEAD_1, "task": "tb", "run": "01"},
                    {"v": 1, "goal": "gB", "event": "review_end", "at": "2026-12-25T10:10:00Z", "round": 1, "rc": 1, "report_file": "missing.json"},
                    {"v": 1, "goal": "gB", "event": "review_start", "at": "2026-12-25T10:20:00Z", "round": 2, "base": BASE_A, "head": HEAD_2, "task": "tb", "run": "02"},
                    {"v": 1, "goal": "gB", "event": "review_end", "at": "2026-12-25T10:25:05Z", "round": 2, "rc": 0, "report_file": "b-r2.json"},
                    {"v": 1, "goal": "gB", "event": "pre_start", "at": "2026-12-25T10:25:10Z", "round": 2, "attempt": 1, "base": BASE_A, "head": HEAD_2},
                    {"v": 1, "goal": "gB", "event": "pre_end", "at": "2026-12-25T10:35:00Z", "attempt": 1, "rc": 0, "log_file": "b-p1.log"},
                    {"v": 1, "goal": "gA1", "event": "commitment", "at": "2026-12-25T09:50:00Z", "pair": 1, "arm": "A", "target_branch": "main"},
                    {"v": 1, "goal": "gA1", "event": "review_end", "at": "2026-12-25T10:05:05Z", "round": 1, "rc": 0, "report_file": "a1-r1.json"},
                    {"v": 1, "goal": "gA1", "event": "pre_start", "at": "2026-12-25T10:00:00Z", "round": 1, "attempt": 1, "base": BASE_A, "head": HEAD_1},
                    {"v": 1, "goal": "gA1", "event": "pre_end", "at": "2026-12-25T10:10:00Z", "attempt": 1, "rc": 0, "log_file": "a1-p1.log"},
                    {"v": 1, "goal": "gA2", "event": "commitment", "at": "2026-12-25T09:50:00Z", "pair": 2, "arm": "A", "target_branch": "main"},
                    {"v": 1, "goal": "gA2", "event": "review_start", "at": "2026-12-25T10:00:00Z", "round": 1, "base": BASE_A, "head": HEAD_1, "task": "ta2", "run": "01"},
                    {"v": 1, "goal": "gA2", "event": "review_end", "at": "2026-12-25T10:05:05Z", "round": 1, "rc": 0, "report_file": "a2-r1.json"},
                    {"v": 1, "goal": "gA2", "event": "pre_start", "at": "2026-12-25T10:00:00Z", "round": 1, "attempt": 1, "base": BASE_A, "head": HEAD_1},
                    {"v": 1, "goal": "gA2", "event": "pre_end", "at": "2026-12-25T10:04:00Z", "attempt": 1, "rc": 0, "log_file": "a2-p1.log"},
                    {"v": 1, "goal": "gA2", "event": "pre_start", "at": "2026-12-25T10:10:00Z", "round": 1, "attempt": 2, "base": BASE_A, "head": HEAD_1},
                    {"v": 1, "goal": "gA2", "event": "pre_end", "at": "2026-12-25T10:20:00Z", "attempt": 2, "rc": 0, "log_file": "a2-p2.log"},
                ],
            )
            proc = run_cli("report", str(j), cwd=root)
            self.assertEqual(proc.returncode, 0, proc.stderr)
            goals = {g["goal"]: g for g in json.loads(proc.stdout)["goals"]}
            self.assertEqual(goals["gB"]["protocol"]["status"], "unconfirmed")
            self.assertIn("review_unconfirmed_round_1", goals["gB"]["protocol"]["unconfirmed_reasons"])
            self.assertEqual(goals["gA1"]["protocol"]["status"], "unconfirmed")
            self.assertIn("review_start_missing_round_1", goals["gA1"]["protocol"]["unconfirmed_reasons"])
            self.assertEqual(goals["gA2"]["protocol"]["status"], "violated")
            self.assertIn("no_overlap_with_review_attempt_2", goals["gA2"]["protocol"]["deviations"])

    def test_exact_20pct_gate_rejects_96m_plus_1ms_and_sub_ms_excess(self):
        with tempfile.TemporaryDirectory(prefix="check-order-fix-") as td:
            root = Path(td)
            events: list[dict[str, object]] = []
            _add_clean_delivered_goal(root, events, goal="p1A", pair=1, arm="A", lead_minutes=100, with_rejection=True)
            _add_clean_delivered_goal(root, events, goal="p1B", pair=1, arm="B", lead_minutes=80, with_rejection=True, editable_delay_sec=20.0)
            _add_clean_delivered_goal(root, events, goal="p2A", pair=2, arm="A", lead_minutes=120, with_rejection=False)
            _add_clean_delivered_goal(root, events, goal="p2B", pair=2, arm="B", lead_minutes=96, with_rejection=False)
            _add_clean_delivered_goal(root, events, goal="p3A", pair=3, arm="A", lead_minutes=160, with_rejection=False)
            _add_clean_delivered_goal(root, events, goal="p3B", pair=3, arm="B", lead_minutes=155, with_rejection=False)

            # Shift p2B delivered by +1 ms (and also test +1 ns!) above 96 minutes
            for extra_ts in ("2026-12-25T11:36:00.001Z", "2026-12-25T11:36:00.000000001Z"):
                mod_events = []
                for ev in events:
                    if ev["goal"] == "p2B" and ev["event"] == "delivered":
                        ev = dict(ev, at=extra_ts)
                    elif ev["goal"] == "p2B" and ev["event"] == "quality":
                        ev = dict(ev, at="2027-01-01T11:36:01Z")
                    mod_events.append(ev)
                j = root / "just_below.jsonl"
                write_jsonl(j, mod_events)
                proc = run_cli("report", str(j), cwd=root)
                self.assertEqual(proc.returncode, 0, proc.stderr)
                rep = json.loads(proc.stdout)
                self.assertEqual(rep["summary"]["evaluation"]["status"], "criteria_not_met", extra_ts)
                self.assertIn("lead_time_reduction_below_20pct", rep["summary"]["evaluation"]["blocking_reasons"])

    def test_delivery_non_monotonic_numbering_revision_epoch_and_post_delivery_rejection_isolation(self):
        with tempfile.TemporaryDirectory(prefix="check-order-fix-") as td:
            root = Path(td)
            # Goal 1: attempt 2 passes at 10:10, attempt 1 fails later at 10:20 -> delivery MUST NOT pass!
            write_review_json(root / "g1-r1.json", task="t1", run="01", started_at="2026-12-25T10:01:00Z", finished_at="2026-12-25T10:05:00Z", gate_passed=True, gating_count=0)
            write_pre_mr_log(root / "g1-p2.log", head=HEAD_1, base=BASE_A, passed=True)
            write_pre_mr_log(root / "g1-p1.log", head=HEAD_1, base=BASE_A, passed=False)

            # Goal 2: H1 passes review+pre-mr, then H2 review fails, then H1 review passes again without re-running pre-mr -> stale across revision change!
            write_review_json(root / "g2-r1.json", task="t2", run="01", started_at="2026-12-25T10:01:00Z", finished_at="2026-12-25T10:05:00Z", gate_passed=True, gating_count=0)
            write_pre_mr_log(root / "g2-p1.log", head=HEAD_1, base=BASE_A, passed=True)
            write_review_json(root / "g2-r2.json", task="t2", run="02", started_at="2026-12-25T10:16:00Z", finished_at="2026-12-25T10:20:00Z", gate_passed=False, gating_count=1)
            write_review_json(root / "g2-r3.json", task="t2", run="03", started_at="2026-12-25T10:22:00Z", finished_at="2026-12-25T10:26:00Z", gate_passed=True, gating_count=0)

            j = root / "epoch.jsonl"
            write_jsonl(
                j,
                [
                    {"v": 1, "goal": "g1", "event": "commitment", "at": "2026-12-25T10:00:00Z", "pair": 1, "arm": "B", "target_branch": "main"},
                    {"v": 1, "goal": "g1", "event": "review_start", "at": "2026-12-25T10:01:00Z", "round": 1, "base": BASE_A, "head": HEAD_1, "task": "t1", "run": "01"},
                    {"v": 1, "goal": "g1", "event": "review_end", "at": "2026-12-25T10:05:05Z", "round": 1, "rc": 0, "report_file": "g1-r1.json"},
                    {"v": 1, "goal": "g1", "event": "pre_start", "at": "2026-12-25T10:10:00Z", "round": 1, "attempt": 2, "base": BASE_A, "head": HEAD_1},
                    {"v": 1, "goal": "g1", "event": "pre_end", "at": "2026-12-25T10:15:00Z", "attempt": 2, "rc": 0, "log_file": "g1-p2.log"},
                    {"v": 1, "goal": "g1", "event": "pre_start", "at": "2026-12-25T10:20:00Z", "round": 1, "attempt": 1, "base": BASE_A, "head": HEAD_1},
                    {"v": 1, "goal": "g1", "event": "pre_end", "at": "2026-12-25T10:25:00Z", "attempt": 1, "rc": 1, "log_file": "g1-p1.log"},
                    {"v": 1, "goal": "g1", "event": "delivered", "at": "2026-12-25T10:30:00Z", "base": BASE_A, "head": HEAD_1, "merge_sha": MERGE_1, "owner_wait_ms": None},
                    {"v": 1, "goal": "g2", "event": "commitment", "at": "2026-12-25T10:00:00Z", "pair": 2, "arm": "B", "target_branch": "main"},
                    {"v": 1, "goal": "g2", "event": "review_start", "at": "2026-12-25T10:01:00Z", "round": 1, "base": BASE_A, "head": HEAD_1, "task": "t2", "run": "01"},
                    {"v": 1, "goal": "g2", "event": "review_end", "at": "2026-12-25T10:05:05Z", "round": 1, "rc": 0, "report_file": "g2-r1.json"},
                    {"v": 1, "goal": "g2", "event": "pre_start", "at": "2026-12-25T10:06:00Z", "round": 1, "attempt": 1, "base": BASE_A, "head": HEAD_1},
                    {"v": 1, "goal": "g2", "event": "pre_end", "at": "2026-12-25T10:15:00Z", "attempt": 1, "rc": 0, "log_file": "g2-p1.log"},
                    {"v": 1, "goal": "g2", "event": "review_start", "at": "2026-12-25T10:16:00Z", "round": 2, "base": BASE_A, "head": HEAD_2, "task": "t2", "run": "02"},
                    {"v": 1, "goal": "g2", "event": "review_end", "at": "2026-12-25T10:20:05Z", "round": 2, "rc": 1, "report_file": "g2-r2.json"},
                    {"v": 1, "goal": "g2", "event": "editable", "at": "2026-12-25T10:20:20Z", "round": 2, "pre_runs": 1},
                    {"v": 1, "goal": "g2", "event": "review_start", "at": "2026-12-25T10:22:00Z", "round": 3, "base": BASE_A, "head": HEAD_1, "task": "t2", "run": "03"},
                    {"v": 1, "goal": "g2", "event": "review_end", "at": "2026-12-25T10:26:05Z", "round": 3, "rc": 0, "report_file": "g2-r3.json"},
                    {"v": 1, "goal": "g2", "event": "delivered", "at": "2026-12-25T10:30:00Z", "base": BASE_A, "head": HEAD_1, "merge_sha": MERGE_1, "owner_wait_ms": None},
                ],
            )
            proc = run_cli("report", str(j), cwd=root)
            self.assertEqual(proc.returncode, 0, proc.stderr)
            goals = {g["goal"]: g for g in json.loads(proc.stdout)["goals"]}
            self.assertFalse(goals["g1"]["delivery_evidence_complete"])
            self.assertIn("delivery_pre_mr_not_passed", goals["g1"]["delivery_evidence_issues"])
            self.assertIn("delivery_pre_mr_non_monotonic_numbering", goals["g1"]["delivery_evidence_issues"])
            self.assertFalse(goals["g2"]["delivery_evidence_complete"])
            self.assertIn("delivery_pre_mr_stale_across_revision_change", goals["g2"]["delivery_evidence_issues"])

            # Post-delivery failed review on six clean first-pass goals MUST NOT supply missing B rejection!
            events6: list[dict[str, object]] = []
            _add_clean_delivered_goal(root, events6, goal="p1A", pair=1, arm="A", lead_minutes=100, with_rejection=False)
            _add_clean_delivered_goal(root, events6, goal="p1B", pair=1, arm="B", lead_minutes=80, with_rejection=False)
            _add_clean_delivered_goal(root, events6, goal="p2A", pair=2, arm="A", lead_minutes=120, with_rejection=False)
            _add_clean_delivered_goal(root, events6, goal="p2B", pair=2, arm="B", lead_minutes=96, with_rejection=False)
            _add_clean_delivered_goal(root, events6, goal="p3A", pair=3, arm="A", lead_minutes=160, with_rejection=False)
            _add_clean_delivered_goal(root, events6, goal="p3B", pair=3, arm="B", lead_minutes=155, with_rejection=False)
            # Append a failed review + editable AFTER p1B delivered at 11:20
            write_review_json(root / "p1B-post.json", task="t-p1B", run="post", started_at="2026-12-25T11:30:00Z", finished_at="2026-12-25T11:35:00Z", gate_passed=False, gating_count=1)
            events6.extend(
                [
                    {"v": 1, "goal": "p1B", "event": "review_start", "at": "2026-12-25T11:30:00Z", "round": 2, "base": BASE_A, "head": HEAD_2, "task": "t-p1B", "run": "post"},
                    {"v": 1, "goal": "p1B", "event": "review_end", "at": "2026-12-25T11:35:05Z", "round": 2, "rc": 1, "report_file": "p1B-post.json"},
                    {"v": 1, "goal": "p1B", "event": "editable", "at": "2026-12-25T11:35:20Z", "round": 2, "pre_runs": 1},
                ]
            )
            j6 = root / "post_del_rej.jsonl"
            write_jsonl(j6, events6)
            proc6 = run_cli("report", str(j6), cwd=root)
            self.assertEqual(proc6.returncode, 0, proc6.stderr)
            rep6 = json.loads(proc6.stdout)
            p1b = {g["goal"]: g for g in rep6["goals"]}["p1B"]
            self.assertEqual(p1b["rejections"], [])
            self.assertTrue(p1b["first_pass_clean"])
            self.assertEqual(rep6["summary"]["rejection_latency_by_arm"]["B"]["rejection_count"], 0)
            self.assertIn("no_measured_b_rejection", rep6["summary"]["evaluation"]["blocking_reasons"])

    def test_named_pipe_duplicate_json_keys_canonical_quality_at_and_branch_and_cli_sanitization(self):
        with tempfile.TemporaryDirectory(prefix="check-order-fix-") as td:
            root = Path(td)
            # Named pipe as journal and as artifact must return exit 1 promptly without hanging
            fifo_j = root / "pipe.jsonl"
            os.mkfifo(fifo_j)
            proc_fj = run_cli("report", str(fifo_j), cwd=root)
            self.assertEqual(proc_fj.returncode, 1)

            fifo_art = root / "pipe.json"
            os.mkfifo(fifo_art)
            j_fa = root / "use_pipe.jsonl"
            write_jsonl(
                j_fa,
                [
                    {"v": 1, "goal": "g1", "event": "review_start", "at": "2026-12-25T10:00:00Z", "round": 1, "base": BASE_A, "head": HEAD_1, "task": "t", "run": "r"},
                    {"v": 1, "goal": "g1", "event": "review_end", "at": "2026-12-25T10:01:00Z", "round": 1, "rc": 0, "report_file": "pipe.json"},
                ],
            )
            proc_fa = run_cli("report", str(j_fa), cwd=root)
            self.assertEqual(proc_fa.returncode, 1)

            # Equivalent quality timestamps across reversed journals -> identical canonical UTC checked_at
            q_z = root / "q_z.jsonl"
            q_off = root / "q_off.jsonl"
            write_jsonl(q_z, [{"v": 1, "goal": "gq", "event": "quality", "at": "2027-01-01T10:00:00Z", "pre_mr_first_defects": 0, "pre_mr_after_review_pass_defects": 0, "missed_7d": 0, "missed_major": False, "missed_critical": False, "data_loss": False, "duplicate_action": False}])
            write_jsonl(q_off, [{"v": 1, "goal": "gq", "event": "quality", "at": "2027-01-01T15:00:00+05:00", "pre_mr_first_defects": 0, "pre_mr_after_review_pass_defects": 0, "missed_7d": 0, "missed_major": False, "missed_critical": False, "data_loss": False, "duplicate_action": False}])
            p_ab = run_cli("report", str(q_z), str(q_off), cwd=root)
            p_ba = run_cli("report", str(q_off), str(q_z), cwd=root)
            self.assertEqual(p_ab.returncode, 0, p_ab.stderr)
            self.assertEqual(p_ab.stdout, p_ba.stdout)
            self.assertEqual(json.loads(p_ab.stdout)["goals"][0]["quality"]["checked_at"], "2027-01-01T10:00:00Z")

            # Duplicate JSON key in journal -> exit 1; duplicate JSON key in review artifact -> unconfirmed
            dup_j = root / "dup_key.jsonl"
            dup_j.write_text('{"v":1,"goal":"g1","event":"quality","at":"2027-01-01T10:00:00Z","pre_mr_first_defects":0,"pre_mr_after_review_pass_defects":0,"missed_major":true,"missed_major":false}\n', encoding="utf-8")
            self.assertEqual(run_cli("report", str(dup_j), cwd=root).returncode, 1)

            dup_art = root / "dup_art.json"
            dup_art.write_text('{"scope":{"task":"t","run":"r"},"stats":{"started_at":"2026-12-25T10:00:01Z","finished_at":"2026-12-25T10:00:30Z"},"gate_passed":false,"gate_passed":true,"gating_count":0,"sources":{"expected":2,"reported":2,"degraded":[]}}', encoding="utf-8")
            j_da = root / "j_da.jsonl"
            write_jsonl(
                j_da,
                [
                    {"v": 1, "goal": "g1", "event": "review_start", "at": "2026-12-25T10:00:00Z", "round": 1, "base": BASE_A, "head": HEAD_1, "task": "t", "run": "r"},
                    {"v": 1, "goal": "g1", "event": "review_end", "at": "2026-12-25T10:01:00Z", "round": 1, "rc": 0, "report_file": "dup_art.json"},
                ],
            )
            p_da = run_cli("report", str(j_da), cwd=root)
            self.assertEqual(p_da.returncode, 0, p_da.stderr)
            self.assertEqual(json.loads(p_da.stdout)["goals"][0]["reviews"][0]["verdict"], "unconfirmed")
            self.assertIn("artifact_invalid_json", json.loads(p_da.stdout)["goals"][0]["reviews"][0]["issues"])

            # Invalid branch names rejected; CLI error never echoes raw argument value
            secret_arg = "/private/secret/canary_value_77"
            proc_cli = run_cli("stamp", "commitment", "--goal", "g1", "--pair", secret_arg, "--arm", "A", "--target-branch", "main", cwd=root)
            self.assertEqual(proc_cli.returncode, 2)
            self.assertNotIn(secret_arg, proc_cli.stdout + proc_cli.stderr)
            proc_br = run_cli("stamp", "commitment", "--goal", "g1", "--pair", "1", "--arm", "A", "--target-branch", "/abs/path", cwd=root)
            self.assertEqual(proc_br.returncode, 2)

            # pre_runs_mismatch still detects pre_mr_running_past_editable contradiction
            write_review_json(root / "r_mm.json", task="tmm", run="01", started_at="2026-12-25T10:00:00Z", finished_at="2026-12-25T10:05:00Z", gate_passed=False, gating_count=1)
            write_pre_mr_log(root / "p_mm.log", head=HEAD_1, base=BASE_A, passed=True)
            j_mm = root / "mm_contra.jsonl"
            write_jsonl(
                j_mm,
                [
                    {"v": 1, "goal": "gMM", "event": "commitment", "at": "2026-12-25T09:50:00Z", "pair": 1, "arm": "B", "target_branch": "main"},
                    {"v": 1, "goal": "gMM", "event": "review_start", "at": "2026-12-25T10:00:00Z", "round": 1, "base": BASE_A, "head": HEAD_1, "task": "tmm", "run": "01"},
                    {"v": 1, "goal": "gMM", "event": "review_end", "at": "2026-12-25T10:05:02Z", "round": 1, "rc": 1, "report_file": "r_mm.json"},
                    {"v": 1, "goal": "gMM", "event": "pre_start", "at": "2026-12-25T10:00:00Z", "round": 1, "attempt": 1, "base": BASE_A, "head": HEAD_1},
                    {"v": 1, "goal": "gMM", "event": "pre_end", "at": "2026-12-25T10:06:00Z", "attempt": 1, "rc": 0, "log_file": "p_mm.log"},
                    {"v": 1, "goal": "gMM", "event": "editable", "at": "2026-12-25T10:05:20Z", "round": 1, "pre_runs": 0},
                ],
            )
            p_mm = run_cli("report", str(j_mm), cwd=root)
            self.assertEqual(p_mm.returncode, 0, p_mm.stderr)
            rej_mm = json.loads(p_mm.stdout)["goals"][0]["rejections"][0]
            self.assertTrue(rej_mm["contradiction"])
            self.assertFalse(rej_mm["under_60s"])
            self.assertIn("pre_runs_mismatch", rej_mm["issues"])
            self.assertIn("pre_mr_running_past_editable", rej_mm["issues"])

    def test_round2_fixes_unconfirmed_pre_mr_overlapping_failure_superseded_pass_post_del_editable_pre_commit_and_orphan_arm_a(self):
        with tempfile.TemporaryDirectory(prefix="check-order-r2-") as td:
            root = Path(td)

            # 1) Missing earlier pre-MR log on valid 6-goal fixture -> must block criteria_met_for_owner_review!
            events6: list[dict[str, object]] = []
            _add_clean_delivered_goal(root, events6, goal="p1A", pair=1, arm="A", lead_minutes=100, with_rejection=True)
            _add_clean_delivered_goal(root, events6, goal="p1B", pair=1, arm="B", lead_minutes=80, with_rejection=True, editable_delay_sec=20.0)
            _add_clean_delivered_goal(root, events6, goal="p2A", pair=2, arm="A", lead_minutes=120, with_rejection=False)
            _add_clean_delivered_goal(root, events6, goal="p2B", pair=2, arm="B", lead_minutes=96, with_rejection=False)
            _add_clean_delivered_goal(root, events6, goal="p3A", pair=3, arm="A", lead_minutes=160, with_rejection=False)
            _add_clean_delivered_goal(root, events6, goal="p3B", pair=3, arm="B", lead_minutes=155, with_rejection=False)
            (root / "p1A-p1.log").unlink()
            j1 = root / "missing_earlier_pre.jsonl"
            write_jsonl(j1, events6)
            rep1 = json.loads(run_cli("report", str(j1), cwd=root).stdout)
            p1a = {g["goal"]: g for g in rep1["goals"]}["p1A"]
            self.assertEqual(p1a["protocol"]["status"], "unconfirmed")
            self.assertIn("pre_mr_unconfirmed_attempt_1", p1a["protocol"]["unconfirmed_reasons"])
            self.assertEqual(rep1["summary"]["evaluation"]["status"], "insufficient_data")

            # 2) Overlapping pre-MR failure finishing after a later-started pass -> invalidates delivery!
            write_review_json(root / "ov-r1.json", task="tov", run="01", started_at="2026-12-25T10:01:00Z", finished_at="2026-12-25T10:04:00Z", gate_passed=True, gating_count=0)
            write_pre_mr_log(root / "ov-p1.log", head=HEAD_1, base=BASE_A, passed=False)
            write_pre_mr_log(root / "ov-p2.log", head=HEAD_1, base=BASE_A, passed=True)
            j2 = root / "overlap_fail.jsonl"
            write_jsonl(
                j2,
                [
                    {"v": 1, "goal": "gOv", "event": "commitment", "at": "2026-12-25T10:00:00Z", "pair": 1, "arm": "B", "target_branch": "main"},
                    {"v": 1, "goal": "gOv", "event": "review_start", "at": "2026-12-25T10:01:00Z", "round": 1, "base": BASE_A, "head": HEAD_1, "task": "tov", "run": "01"},
                    {"v": 1, "goal": "gOv", "event": "review_end", "at": "2026-12-25T10:04:05Z", "round": 1, "rc": 0, "report_file": "ov-r1.json"},
                    {"v": 1, "goal": "gOv", "event": "pre_start", "at": "2026-12-25T10:05:00Z", "round": 1, "attempt": 1, "base": BASE_A, "head": HEAD_1},
                    {"v": 1, "goal": "gOv", "event": "pre_start", "at": "2026-12-25T10:06:00Z", "round": 1, "attempt": 2, "base": BASE_A, "head": HEAD_1},
                    {"v": 1, "goal": "gOv", "event": "pre_end", "at": "2026-12-25T10:15:00Z", "attempt": 2, "rc": 0, "log_file": "ov-p2.log"},
                    {"v": 1, "goal": "gOv", "event": "pre_end", "at": "2026-12-25T10:20:00Z", "attempt": 1, "rc": 1, "log_file": "ov-p1.log"},
                    {"v": 1, "goal": "gOv", "event": "delivered", "at": "2026-12-25T10:25:00Z", "base": BASE_A, "head": HEAD_1, "merge_sha": MERGE_1, "owner_wait_ms": None},
                ],
            )
            rep2 = json.loads(run_cli("report", str(j2), cwd=root).stdout)
            self.assertFalse(rep2["goals"][0]["delivery_evidence_complete"])
            self.assertIn("delivery_pre_mr_later_failure", rep2["goals"][0]["delivery_evidence_issues"])

            # 3) Arm B linking pre-MR to superseded historical H1 pass during round 3 -> violated!
            write_review_json(root / "sup-r1.json", task="tsup", run="01", started_at="2026-12-25T10:01:00Z", finished_at="2026-12-25T10:04:00Z", gate_passed=True, gating_count=0)
            write_review_json(root / "sup-r2.json", task="tsup", run="02", started_at="2026-12-25T10:06:00Z", finished_at="2026-12-25T10:09:00Z", gate_passed=False, gating_count=1)
            write_review_json(root / "sup-r3.json", task="tsup", run="03", started_at="2026-12-25T10:11:00Z", finished_at="2026-12-25T10:16:00Z", gate_passed=True, gating_count=0)
            write_pre_mr_log(root / "sup-p1.log", head=HEAD_1, base=BASE_A, passed=True)
            j3 = root / "superseded.jsonl"
            write_jsonl(
                j3,
                [
                    {"v": 1, "goal": "gSup", "event": "commitment", "at": "2026-12-25T10:00:00Z", "pair": 1, "arm": "B", "target_branch": "main"},
                    {"v": 1, "goal": "gSup", "event": "review_start", "at": "2026-12-25T10:01:00Z", "round": 1, "base": BASE_A, "head": HEAD_1, "task": "tsup", "run": "01"},
                    {"v": 1, "goal": "gSup", "event": "review_end", "at": "2026-12-25T10:04:05Z", "round": 1, "rc": 0, "report_file": "sup-r1.json"},
                    {"v": 1, "goal": "gSup", "event": "review_start", "at": "2026-12-25T10:06:00Z", "round": 2, "base": BASE_A, "head": HEAD_2, "task": "tsup", "run": "02"},
                    {"v": 1, "goal": "gSup", "event": "review_end", "at": "2026-12-25T10:09:05Z", "round": 2, "rc": 1, "report_file": "sup-r2.json"},
                    {"v": 1, "goal": "gSup", "event": "editable", "at": "2026-12-25T10:09:20Z", "round": 2, "pre_runs": 0},
                    {"v": 1, "goal": "gSup", "event": "review_start", "at": "2026-12-25T10:11:00Z", "round": 3, "base": BASE_A, "head": HEAD_1, "task": "tsup", "run": "03"},
                    {"v": 1, "goal": "gSup", "event": "pre_start", "at": "2026-12-25T10:12:00Z", "round": 1, "attempt": 1, "base": BASE_A, "head": HEAD_1},
                    {"v": 1, "goal": "gSup", "event": "review_end", "at": "2026-12-25T10:16:05Z", "round": 3, "rc": 0, "report_file": "sup-r3.json"},
                    {"v": 1, "goal": "gSup", "event": "pre_end", "at": "2026-12-25T10:25:00Z", "attempt": 1, "rc": 0, "log_file": "sup-p1.log"},
                ],
            )
            rep3 = json.loads(run_cli("report", str(j3), cwd=root).stdout)
            self.assertEqual(rep3["goals"][0]["protocol"]["status"], "violated")
            self.assertIn("pre_mr_linked_to_superseded_review_attempt_1", rep3["goals"][0]["protocol"]["deviations"])

            # 4) Post-delivery editable cannot satisfy a pre-delivery rejection measurement
            write_pre_mr_log(root / "p1A-p1.log", head=HEAD_1, base=BASE_A, passed=True)
            mod_ed = []
            for ev in events6:
                if ev["goal"] == "p1A" and ev["event"] == "editable":
                    ev = dict(ev, at="2026-12-25T12:00:00Z", pre_runs=2)
                elif ev["goal"] == "p1A" and ev["event"] == "first_edit":
                    continue
                mod_ed.append(ev)
            j4 = root / "post_del_ed.jsonl"
            write_jsonl(j4, mod_ed)
            rep4 = json.loads(run_cli("report", str(j4), cwd=root).stdout)
            p1a_4 = {g["goal"]: g for g in rep4["goals"]}["p1A"]
            self.assertIsNone(p1a_4["rejections"][0]["editable_delay_ms"])
            self.assertIn("editable_missing", p1a_4["rejections"][0]["issues"])
            self.assertEqual(rep4["summary"]["evaluation"]["status"], "insufficient_data")

            # 5) Checks completed before commitment -> activity_before_commitment excludes pair from complete lead time
            mod_comm = []
            for ev in events6:
                if ev["goal"] == "p2B" and ev["event"] == "commitment":
                    ev = dict(ev, at="2026-12-25T11:35:00Z")
                mod_comm.append(ev)
            j5 = root / "pre_comm.jsonl"
            write_jsonl(j5, mod_comm)
            rep5 = json.loads(run_cli("report", str(j5), cwd=root).stdout)
            p2b_5 = {g["goal"]: g for g in rep5["goals"]}["p2B"]
            self.assertIn("activity_before_commitment", p2b_5["issues"])
            self.assertEqual(rep5["summary"]["pair_count_complete"], 2)
            self.assertEqual(rep5["summary"]["evaluation"]["status"], "insufficient_data")

            # 6) Arm A unlinked round with plausible orphan pre_end -> unconfirmed (NOT violated)
            write_review_json(root / "oa-r1.json", task="toa", run="01", started_at="2026-12-25T10:00:00Z", finished_at="2026-12-25T10:05:00Z", gate_passed=True, gating_count=0)
            write_pre_mr_log(root / "oa-p1.log", head=HEAD_1, base=BASE_A, passed=True)
            j6 = root / "orphan_arm_a.jsonl"
            write_jsonl(
                j6,
                [
                    {"v": 1, "goal": "gOA", "event": "commitment", "at": "2026-12-25T09:50:00Z", "pair": 1, "arm": "A", "target_branch": "main"},
                    {"v": 1, "goal": "gOA", "event": "review_start", "at": "2026-12-25T10:00:00Z", "round": 1, "base": BASE_A, "head": HEAD_1, "task": "toa", "run": "01"},
                    {"v": 1, "goal": "gOA", "event": "review_end", "at": "2026-12-25T10:05:02Z", "round": 1, "rc": 0, "report_file": "oa-r1.json"},
                    {"v": 1, "goal": "gOA", "event": "pre_end", "at": "2026-12-25T10:10:00Z", "attempt": 1, "rc": 0, "log_file": "oa-p1.log"},
                ],
            )
            rep6 = json.loads(run_cli("report", str(j6), cwd=root).stdout)
            self.assertEqual(rep6["goals"][0]["protocol"]["status"], "unconfirmed")
            self.assertIn("unlinked_orphan_pre_mr_possible_round_1", rep6["goals"][0]["protocol"]["unconfirmed_reasons"])

    def test_round3_fixes_overlapping_arm_b_review_nonzero_pre_mr_evidence_startless_post_del_and_orphan_reaction(self):
        with tempfile.TemporaryDirectory(prefix="check-order-r3-") as td:
            root = Path(td)

            # 1) Arm B: earlier-started round 1 overlaps round 2 pass and rejects at 10:10 -> pre-mr at 10:08 or 10:11 MUST violate!
            write_review_json(root / "r1.json", task="tb3", run="01", started_at="2026-12-25T10:00:00Z", finished_at="2026-12-25T10:10:00Z", gate_passed=False, gating_count=1)
            write_review_json(root / "r2.json", task="tb3", run="02", started_at="2026-12-25T10:02:00Z", finished_at="2026-12-25T10:07:00Z", gate_passed=True, gating_count=0)
            write_pre_mr_log(root / "p1.log", head=HEAD_1, base=BASE_A, passed=True)
            for pre_start_ts in ("2026-12-25T10:08:00Z", "2026-12-25T10:11:00Z"):
                j_ov = root / "arm_b_overlap.jsonl"
                write_jsonl(
                    j_ov,
                    [
                        {"v": 1, "goal": "gBov", "event": "commitment", "at": "2026-12-25T09:59:00Z", "pair": 1, "arm": "B", "target_branch": "main"},
                        {"v": 1, "goal": "gBov", "event": "review_start", "at": "2026-12-25T10:00:00Z", "round": 1, "base": BASE_A, "head": HEAD_1, "task": "tb3", "run": "01"},
                        {"v": 1, "goal": "gBov", "event": "review_start", "at": "2026-12-25T10:02:00Z", "round": 2, "base": BASE_A, "head": HEAD_1, "task": "tb3", "run": "02"},
                        {"v": 1, "goal": "gBov", "event": "review_end", "at": "2026-12-25T10:07:05Z", "round": 2, "rc": 0, "report_file": "r2.json"},
                        {"v": 1, "goal": "gBov", "event": "review_end", "at": "2026-12-25T10:10:05Z", "round": 1, "rc": 1, "report_file": "r1.json"},
                        {"v": 1, "goal": "gBov", "event": "editable", "at": "2026-12-25T10:10:20Z", "round": 1, "pre_runs": 1 if pre_start_ts == "2026-12-25T10:08:00Z" else 0},
                        {"v": 1, "goal": "gBov", "event": "pre_start", "at": pre_start_ts, "round": 2, "attempt": 1, "base": BASE_A, "head": HEAD_1},
                        {"v": 1, "goal": "gBov", "event": "pre_end", "at": "2026-12-25T10:20:00Z", "attempt": 1, "rc": 0, "log_file": "p1.log"},
                    ],
                )
                rep_ov = json.loads(run_cli("report", str(j_ov), cwd=root).stdout)
                self.assertEqual(rep_ov["goals"][0]["protocol"]["status"], "violated", pre_start_ts)
                self.assertIn("pre_mr_linked_to_superseded_review_attempt_1", rep_ov["goals"][0]["protocol"]["deviations"])

            # 2) Nonzero pre-MR: early dirty-tree failure stays failed; missing log / wrong HEAD / negative duration become unconfirmed and negative excluded from sum!
            (root / "dirty.log").write_text("Expected clean HEAD 1111111111111111111111111111111111111111\n", encoding="utf-8")
            write_pre_mr_log(root / "wrong_head.log", head=HEAD_2, base=BASE_A, passed=False)
            write_review_json(root / "rf.json", task="tf", run="01", started_at="2026-12-25T10:01:00Z", finished_at="2026-12-25T10:02:00Z", gate_passed=True, gating_count=0)
            j_nz = root / "nonzero.jsonl"
            write_jsonl(
                j_nz,
                [
                    {"v": 1, "goal": "gNZ", "event": "commitment", "at": "2026-12-25T10:00:00Z", "pair": 1, "arm": "B", "target_branch": "main"},
                    {"v": 1, "goal": "gNZ", "event": "review_start", "at": "2026-12-25T10:01:00Z", "round": 1, "base": BASE_A, "head": HEAD_1, "task": "tf", "run": "01"},
                    {"v": 1, "goal": "gNZ", "event": "review_end", "at": "2026-12-25T10:02:05Z", "round": 1, "rc": 0, "report_file": "rf.json"},
                    # Attempt 1: legitimate early dirty-tree failure -> failed
                    {"v": 1, "goal": "gNZ", "event": "pre_start", "at": "2026-12-25T10:03:00Z", "round": 1, "attempt": 1, "base": BASE_A, "head": HEAD_1},
                    {"v": 1, "goal": "gNZ", "event": "pre_end", "at": "2026-12-25T10:04:00Z", "attempt": 1, "rc": 1, "log_file": "dirty.log"},
                    # Attempt 2: missing log -> unconfirmed
                    {"v": 1, "goal": "gNZ", "event": "pre_start", "at": "2026-12-25T10:05:00Z", "round": 1, "attempt": 2, "base": BASE_A, "head": HEAD_1},
                    {"v": 1, "goal": "gNZ", "event": "pre_end", "at": "2026-12-25T10:06:00Z", "attempt": 2, "rc": 1, "log_file": "absent.log"},
                    # Attempt 3: wrong HEAD in log -> unconfirmed
                    {"v": 1, "goal": "gNZ", "event": "pre_start", "at": "2026-12-25T10:07:00Z", "round": 1, "attempt": 3, "base": BASE_A, "head": HEAD_1},
                    {"v": 1, "goal": "gNZ", "event": "pre_end", "at": "2026-12-25T10:08:00Z", "attempt": 3, "rc": 1, "log_file": "wrong_head.log"},
                    # Attempt 4: negative duration -> unconfirmed and excluded from pre_mr_duration_sum_ms
                    {"v": 1, "goal": "gNZ", "event": "pre_start", "at": "2026-12-25T10:15:00Z", "round": 1, "attempt": 4, "base": BASE_A, "head": HEAD_1},
                    {"v": 1, "goal": "gNZ", "event": "pre_end", "at": "2026-12-25T10:10:00Z", "attempt": 4, "rc": 1, "log_file": "dirty.log"},
                ],
            )
            rep_nz = json.loads(run_cli("report", str(j_nz), cwd=root).stdout)
            atts = {p["attempt"]: p for p in rep_nz["goals"][0]["pre_mr_attempts"]}
            self.assertEqual(atts[1]["status"], "failed")
            self.assertEqual(atts[2]["status"], "unconfirmed")
            self.assertEqual(atts[3]["status"], "unconfirmed")
            self.assertIn("head_mismatch", atts[3]["issues"])
            self.assertEqual(atts[4]["status"], "unconfirmed")
            self.assertEqual(atts[4]["duration_ms"], -300_000)
            # Only non-negative durations (attempts 1, 2, 3 = 60s each = 180s) are summed
            self.assertEqual(rep_nz["goals"][0]["check_costs"]["pre_mr_duration_sum_ms"], 180_000)
            self.assertEqual(rep_nz["goals"][0]["protocol"]["status"], "unconfirmed")

            # 3) Startless pre_end ending after delivery stays in pre-delivery candidate set & invalidates delivery!
            events6: list[dict[str, object]] = []
            _add_clean_delivered_goal(root, events6, goal="p1A", pair=1, arm="A", lead_minutes=100, with_rejection=True)
            _add_clean_delivered_goal(root, events6, goal="p1B", pair=1, arm="B", lead_minutes=80, with_rejection=True, editable_delay_sec=20.0)
            _add_clean_delivered_goal(root, events6, goal="p2A", pair=2, arm="A", lead_minutes=120, with_rejection=False)
            _add_clean_delivered_goal(root, events6, goal="p2B", pair=2, arm="B", lead_minutes=96, with_rejection=False)
            _add_clean_delivered_goal(root, events6, goal="p3A", pair=3, arm="A", lead_minutes=160, with_rejection=False)
            _add_clean_delivered_goal(root, events6, goal="p3B", pair=3, arm="B", lead_minutes=155, with_rejection=False)

            ev_startless = list(events6)
            ev_startless.append({"v": 1, "goal": "p2B", "event": "pre_end", "at": "2026-12-25T11:40:00Z", "attempt": 2, "rc": 1, "log_file": "dirty.log"})
            j_sl = root / "startless.jsonl"
            write_jsonl(j_sl, ev_startless)
            rep_sl = json.loads(run_cli("report", str(j_sl), cwd=root).stdout)
            p2b_sl = {g["goal"]: g for g in rep_sl["goals"]}["p2B"]
            self.assertFalse(p2b_sl["delivery_evidence_complete"])
            self.assertIn("delivery_pre_mr_order_ambiguous", p2b_sl["delivery_evidence_issues"])
            self.assertEqual(rep_sl["summary"]["evaluation"]["status"], "insufficient_data")

            # 4) Post-delivery review round 2 MUST NOT hide a pre-delivery orphan editable for round 2!
            ev_orph = list(events6)
            ev_orph.append({"v": 1, "goal": "p2B", "event": "editable", "at": "2026-12-25T11:00:00Z", "round": 2, "pre_runs": 1})
            ev_orph.append({"v": 1, "goal": "p2B", "event": "review_start", "at": "2026-12-25T11:50:00Z", "round": 2, "base": BASE_A, "head": HEAD_2, "task": "t-p2B", "run": "post2"})
            j_or = root / "orphan_hidden.jsonl"
            write_jsonl(j_or, ev_orph)
            rep_or = json.loads(run_cli("report", str(j_or), cwd=root).stdout)
            p2b_or = {g["goal"]: g for g in rep_or["goals"]}["p2B"]
            self.assertIn("editable_without_confirmed_rejection_round_2", p2b_or["issues"])
            self.assertEqual(rep_or["summary"]["evaluation"]["status"], "insufficient_data")

    def test_round4_fixes_nonzero_pre_mr_log_evidence_inverted_post_del_start_and_arm_b_review_overlap(self):
        with tempfile.TemporaryDirectory(prefix="check-order-r4-") as td:
            root = Path(td)
            # 1) Nonzero pre-mr evidence: empty log, wrong Expected clean HEAD, and pass marker on rc=1 -> unconfirmed!
            (root / "empty.log").write_text("", encoding="utf-8")
            (root / "wrong_clean.log").write_text(f"Expected clean HEAD {HEAD_2}\n", encoding="utf-8")
            (root / "ok_clean.log").write_text(f"Expected clean HEAD {HEAD_1}\n", encoding="utf-8")
            write_pre_mr_log(root / "passed_log.log", head=HEAD_1, base=BASE_A, passed=True)
            write_review_json(root / "r1.json", task="tr4", run="01", started_at="2026-12-25T10:01:00Z", finished_at="2026-12-25T10:02:00Z", gate_passed=True, gating_count=0)
            j_ev = root / "nonzero_ev.jsonl"
            write_jsonl(
                j_ev,
                [
                    {"v": 1, "goal": "gEV", "event": "commitment", "at": "2026-12-25T10:00:00Z", "pair": 1, "arm": "B", "target_branch": "main"},
                    {"v": 1, "goal": "gEV", "event": "review_start", "at": "2026-12-25T10:01:00Z", "round": 1, "base": BASE_A, "head": HEAD_1, "task": "tr4", "run": "01"},
                    {"v": 1, "goal": "gEV", "event": "review_end", "at": "2026-12-25T10:02:05Z", "round": 1, "rc": 0, "report_file": "r1.json"},
                    {"v": 1, "goal": "gEV", "event": "pre_start", "at": "2026-12-25T10:03:00Z", "round": 1, "attempt": 1, "base": BASE_A, "head": HEAD_1},
                    {"v": 1, "goal": "gEV", "event": "pre_end", "at": "2026-12-25T10:04:00Z", "attempt": 1, "rc": 1, "log_file": "empty.log"},
                    {"v": 1, "goal": "gEV", "event": "pre_start", "at": "2026-12-25T10:05:00Z", "round": 1, "attempt": 2, "base": BASE_A, "head": HEAD_1},
                    {"v": 1, "goal": "gEV", "event": "pre_end", "at": "2026-12-25T10:06:00Z", "attempt": 2, "rc": 1, "log_file": "wrong_clean.log"},
                    {"v": 1, "goal": "gEV", "event": "pre_start", "at": "2026-12-25T10:07:00Z", "round": 1, "attempt": 3, "base": BASE_A, "head": HEAD_1},
                    {"v": 1, "goal": "gEV", "event": "pre_end", "at": "2026-12-25T10:08:00Z", "attempt": 3, "rc": 1, "log_file": "passed_log.log"},
                    {"v": 1, "goal": "gEV", "event": "pre_start", "at": "2026-12-25T10:09:00Z", "round": 1, "attempt": 4, "base": BASE_A, "head": HEAD_1},
                    {"v": 1, "goal": "gEV", "event": "pre_end", "at": "2026-12-25T10:10:00Z", "attempt": 4, "rc": 1, "log_file": "ok_clean.log"},
                ],
            )
            rep_ev = json.loads(run_cli("report", str(j_ev), cwd=root).stdout)
            atts = {p["attempt"]: p for p in rep_ev["goals"][0]["pre_mr_attempts"]}
            self.assertEqual(atts[1]["status"], "unconfirmed")
            self.assertIn("failure_evidence_missing", atts[1]["issues"])
            self.assertEqual(atts[2]["status"], "unconfirmed")
            self.assertIn("head_mismatch", atts[2]["issues"])
            self.assertEqual(atts[3]["status"], "unconfirmed")
            self.assertIn("pass_marker_on_nonzero_rc", atts[3]["issues"])
            self.assertEqual(atts[4]["status"], "failed")

            # 2) Post-delivery pre_start (11:40) with pre-delivery pre_end (11:10 < 11:36) MUST invalidate delivery!
            events6: list[dict[str, object]] = []
            _add_clean_delivered_goal(root, events6, goal="p1A", pair=1, arm="A", lead_minutes=100, with_rejection=True)
            _add_clean_delivered_goal(root, events6, goal="p1B", pair=1, arm="B", lead_minutes=80, with_rejection=True, editable_delay_sec=20.0)
            _add_clean_delivered_goal(root, events6, goal="p2A", pair=2, arm="A", lead_minutes=120, with_rejection=False)
            _add_clean_delivered_goal(root, events6, goal="p2B", pair=2, arm="B", lead_minutes=96, with_rejection=False)
            _add_clean_delivered_goal(root, events6, goal="p3A", pair=3, arm="A", lead_minutes=160, with_rejection=False)
            _add_clean_delivered_goal(root, events6, goal="p3B", pair=3, arm="B", lead_minutes=155, with_rejection=False)
            ev_inv = list(events6)
            ev_inv.append({"v": 1, "goal": "p2B", "event": "pre_start", "at": "2026-12-25T11:40:00Z", "round": 1, "attempt": 2, "base": BASE_A, "head": HEAD_1})
            ev_inv.append({"v": 1, "goal": "p2B", "event": "pre_end", "at": "2026-12-25T11:10:00Z", "attempt": 2, "rc": 1, "log_file": "ok_clean.log"})
            j_inv = root / "inverted.jsonl"
            write_jsonl(j_inv, ev_inv)
            rep_inv = json.loads(run_cli("report", str(j_inv), cwd=root).stdout)
            p2b_inv = {g["goal"]: g for g in rep_inv["goals"]}["p2B"]
            self.assertFalse(p2b_inv["delivery_evidence_complete"])
            self.assertIn("delivery_pre_mr_contradictory_interval", p2b_inv["delivery_evidence_issues"])
            self.assertEqual(rep_inv["summary"]["evaluation"]["status"], "insufficient_data")

            # 3) Arm B: rejecting review starting during an already-running pre-MR MUST violate protocol!
            write_review_json(root / "ov2-r1.json", task="tov2", run="01", started_at="2026-12-25T10:00:00Z", finished_at="2026-12-25T10:03:00Z", gate_passed=True, gating_count=0)
            write_review_json(root / "ov2-r2.json", task="tov2", run="02", started_at="2026-12-25T10:05:00Z", finished_at="2026-12-25T10:10:00Z", gate_passed=False, gating_count=1)
            j_ov2 = root / "arm_b_late_rev_overlap.jsonl"
            write_jsonl(
                j_ov2,
                [
                    {"v": 1, "goal": "gBov2", "event": "commitment", "at": "2026-12-25T09:59:00Z", "pair": 1, "arm": "B", "target_branch": "main"},
                    {"v": 1, "goal": "gBov2", "event": "review_start", "at": "2026-12-25T10:00:00Z", "round": 1, "base": BASE_A, "head": HEAD_1, "task": "tov2", "run": "01"},
                    {"v": 1, "goal": "gBov2", "event": "review_end", "at": "2026-12-25T10:03:05Z", "round": 1, "rc": 0, "report_file": "ov2-r1.json"},
                    {"v": 1, "goal": "gBov2", "event": "pre_start", "at": "2026-12-25T10:04:00Z", "round": 1, "attempt": 1, "base": BASE_A, "head": HEAD_1},
                    {"v": 1, "goal": "gBov2", "event": "review_start", "at": "2026-12-25T10:05:00Z", "round": 2, "base": BASE_A, "head": HEAD_1, "task": "tov2", "run": "02"},
                    {"v": 1, "goal": "gBov2", "event": "pre_end", "at": "2026-12-25T10:09:00Z", "attempt": 1, "rc": 0, "log_file": "passed_log.log"},
                    {"v": 1, "goal": "gBov2", "event": "review_end", "at": "2026-12-25T10:10:05Z", "round": 2, "rc": 1, "report_file": "ov2-r2.json"},
                    {"v": 1, "goal": "gBov2", "event": "editable", "at": "2026-12-25T10:10:20Z", "round": 2, "pre_runs": 1},
                ],
            )
            rep_ov2 = json.loads(run_cli("report", str(j_ov2), cwd=root).stdout)
            self.assertEqual(rep_ov2["goals"][0]["protocol"]["status"], "violated")
            self.assertIn("pre_mr_overlaps_review_attempt_1_round_2", rep_ov2["goals"][0]["protocol"]["deviations"])

    def test_round5_fixes_out_of_window_review_pre_delivery_cutoff_and_base_unavailable_conflict(self):
        with tempfile.TemporaryDirectory(prefix="check-order-r5-") as td:
            root = Path(td)
            # 1) Identity-matched revmux report with pre-delivery timestamps (11:10..11:25 < delivery 11:36)
            #    despite post-delivery journal stamps (11:40..11:45) MUST invalidate delivery and owner review!
            events6: list[dict[str, object]] = []
            _add_clean_delivered_goal(root, events6, goal="p1A", pair=1, arm="A", lead_minutes=100, with_rejection=True)
            _add_clean_delivered_goal(root, events6, goal="p1B", pair=1, arm="B", lead_minutes=80, with_rejection=True, editable_delay_sec=20.0)
            _add_clean_delivered_goal(root, events6, goal="p2A", pair=2, arm="A", lead_minutes=120, with_rejection=False)
            _add_clean_delivered_goal(root, events6, goal="p2B", pair=2, arm="B", lead_minutes=96, with_rejection=False)
            _add_clean_delivered_goal(root, events6, goal="p3A", pair=3, arm="A", lead_minutes=160, with_rejection=False)
            _add_clean_delivered_goal(root, events6, goal="p3B", pair=3, arm="B", lead_minutes=155, with_rejection=False)

            write_review_json(
                root / "p2B-oow.json",
                task="t-p2B",
                run="02-oow",
                started_at="2026-12-25T11:10:00Z",
                finished_at="2026-12-25T11:25:00Z",
                gate_passed=False,
                gating_count=1,
            )
            ev_oow = list(events6)
            ev_oow.extend(
                [
                    {"v": 1, "goal": "p2B", "event": "review_start", "at": "2026-12-25T11:40:00Z", "round": 2, "base": BASE_A, "head": HEAD_1, "task": "t-p2B", "run": "02-oow"},
                    {"v": 1, "goal": "p2B", "event": "review_end", "at": "2026-12-25T11:45:00Z", "round": 2, "rc": 1, "report_file": "p2B-oow.json"},
                ]
            )
            j_oow = root / "oow_cutoff.jsonl"
            write_jsonl(j_oow, ev_oow)
            rep_oow = json.loads(run_cli("report", str(j_oow), cwd=root).stdout)
            p2b = {g["goal"]: g for g in rep_oow["goals"]}["p2B"]
            r2 = {r["round"]: r for r in p2b["reviews"]}[2]
            self.assertIsNone(r2["duration_ms"])
            self.assertEqual(r2["verdict"], "unconfirmed")
            self.assertFalse(p2b["delivery_evidence_complete"])
            self.assertIn("delivery_review_contradictory_interval", p2b["delivery_evidence_issues"])
            self.assertEqual(p2b["protocol"]["status"], "unconfirmed")
            self.assertEqual(rep_oow["summary"]["evaluation"]["status"], "insufficient_data")

            # 2) Nonzero pre-mr log with BOTH Comparing with base B (wrong base) AND base-unavailable marker -> unconfirmed!
            (root / "both_wrong_base.log").write_text(
                f"Checking HEAD {HEAD_1}\nComparing with base {BASE_B}\nDiff base unavailable or not an ancestor; running full local checks.\n",
                encoding="utf-8",
            )
            (root / "both_same_base.log").write_text(
                f"Checking HEAD {HEAD_1}\nComparing with base {BASE_A}\nDiff base unavailable or not an ancestor; running full local checks.\n",
                encoding="utf-8",
            )
            write_review_json(root / "rb.json", task="trb", run="01", started_at="2026-12-25T10:01:00Z", finished_at="2026-12-25T10:02:00Z", gate_passed=True, gating_count=0)
            j_bc = root / "base_conflict.jsonl"
            write_jsonl(
                j_bc,
                [
                    {"v": 1, "goal": "gBC", "event": "commitment", "at": "2026-12-25T10:00:00Z", "pair": 1, "arm": "B", "target_branch": "main"},
                    {"v": 1, "goal": "gBC", "event": "review_start", "at": "2026-12-25T10:01:00Z", "round": 1, "base": BASE_A, "head": HEAD_1, "task": "trb", "run": "01"},
                    {"v": 1, "goal": "gBC", "event": "review_end", "at": "2026-12-25T10:02:05Z", "round": 1, "rc": 0, "report_file": "rb.json"},
                    {"v": 1, "goal": "gBC", "event": "pre_start", "at": "2026-12-25T10:03:00Z", "round": 1, "attempt": 1, "base": BASE_A, "head": HEAD_1},
                    {"v": 1, "goal": "gBC", "event": "pre_end", "at": "2026-12-25T10:04:00Z", "attempt": 1, "rc": 1, "log_file": "both_wrong_base.log"},
                    {"v": 1, "goal": "gBC", "event": "pre_start", "at": "2026-12-25T10:05:00Z", "round": 1, "attempt": 2, "base": BASE_A, "head": HEAD_1},
                    {"v": 1, "goal": "gBC", "event": "pre_end", "at": "2026-12-25T10:06:00Z", "attempt": 2, "rc": 1, "log_file": "both_same_base.log"},
                ],
            )
            rep_bc = json.loads(run_cli("report", str(j_bc), cwd=root).stdout)
            atts_bc = {p["attempt"]: p for p in rep_bc["goals"][0]["pre_mr_attempts"]}
            self.assertEqual(atts_bc[1]["status"], "unconfirmed")
            self.assertIn("base_mismatch", atts_bc[1]["issues"])
            self.assertIn("base_marker_conflict", atts_bc[1]["issues"])
            self.assertEqual(atts_bc[2]["status"], "unconfirmed")
            self.assertIn("base_marker_conflict", atts_bc[2]["issues"])

            # 3) Partial artifact timestamps (missing started_at OR missing finished_at) still trigger delivery cutoff!
            for case_name, stats_obj in (
                ("only_finished", {"finished_at": "2026-12-25T11:25:00Z"}),
                ("only_started", {"started_at": "2026-12-25T11:10:00Z"}),
            ):
                fn = f"p2B-{case_name}.json"
                (root / fn).write_text(
                    json.dumps(
                        {
                            "scope": {"task": "t-p2B", "run": f"02-{case_name}"},
                            "stats": stats_obj,
                            "gate_passed": False,
                            "gating_count": 1,
                            "sources": {"expected": 2, "reported": 2, "degraded": []},
                        }
                    ),
                    encoding="utf-8",
                )
                ev_part = list(events6)
                ev_part.extend(
                    [
                        {"v": 1, "goal": "p2B", "event": "review_start", "at": "2026-12-25T11:40:00Z", "round": 2, "base": BASE_A, "head": HEAD_1, "task": "t-p2B", "run": f"02-{case_name}"},
                        {"v": 1, "goal": "p2B", "event": "review_end", "at": "2026-12-25T11:45:00Z", "round": 2, "rc": 1, "report_file": fn},
                    ]
                )
                j_part = root / f"{case_name}.jsonl"
                write_jsonl(j_part, ev_part)
                rep_part = json.loads(run_cli("report", str(j_part), cwd=root).stdout)
                p2b_p = {g["goal"]: g for g in rep_part["goals"]}["p2B"]
                self.assertFalse(p2b_p["delivery_evidence_complete"], case_name)
                self.assertIn("delivery_review_contradictory_interval", p2b_p["delivery_evidence_issues"], case_name)
                self.assertEqual(rep_part["summary"]["evaluation"]["status"], "insufficient_data", case_name)

    def test_cli_subprocess_entrypoint_exit_codes_and_cwd(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            # rc=0 via real subprocess with relative path resolved against cwd.
            j = root / "sample.jsonl"
            write_jsonl(j, [])
            res_ok = run_cli("report", "sample.jsonl", cwd=root, force_subprocess=True)
            self.assertEqual(res_ok.returncode, 0, res_ok.stderr)
            self.assertEqual(json.loads(res_ok.stdout)["goals"], [])

            # rc=2 on invalid arguments via real subprocess.
            res_bad = run_cli("report", "--nonexistent-flag", cwd=root, force_subprocess=True)
            self.assertEqual(res_bad.returncode, 2)

            # rc=1 on missing journal file via real subprocess.
            res_missing = run_cli("report", "missing.jsonl", cwd=root, force_subprocess=True)
            self.assertNotEqual(res_missing.returncode, 0)


if __name__ == "__main__":
    unittest.main()
