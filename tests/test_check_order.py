"""Tests for the offline check-order protocol analyzer (scripts/check_order.py)."""
from __future__ import annotations

import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest

ROOT = Path(__file__).resolve().parent.parent
SCRIPT = ROOT / "scripts" / "check_order.py"

BASE_A = "40768f4b58645e2696241166ba1a3585b75d7ecd"
BASE_B = "c12e6c91c4233fef1c9750db2f4650139d7ecbb6"
HEAD_1 = "1111111111111111111111111111111111111111"
HEAD_2 = "2222222222222222222222222222222222222222"
MERGE_1 = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"


def run_cli(*args: str, cwd: Path | None = None, env: dict[str, str] | None = None) -> subprocess.CompletedProcess[str]:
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


if __name__ == "__main__":
    unittest.main()
