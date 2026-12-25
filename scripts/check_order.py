#!/usr/bin/env python3
"""Offline check-order comparison protocol stamper and deterministic report analyzer.

Standard library only. Does not invoke Git, revmux, daemons, network, or shell commands.
Wall clock is read only by `stamp` when `--at` is omitted; `report` is purely deterministic.
"""
from __future__ import annotations

import argparse
import calendar
from datetime import datetime, timezone
import errno
import json
import os
from pathlib import Path
import re
import stat
import sys
from typing import Any

SCHEMA_VERSION = 1
NS_PER_MS = 1_000_000
NS_PER_SEC = 1_000_000_000
SIXTY_SECONDS_NS = 60 * NS_PER_SEC
SEVEN_DAYS_NS = 168 * 3600 * NS_PER_SEC

RE_RFC3339 = re.compile(
    r"^(\d{4})-(\d{2})-(\d{2})[Tt](\d{2}):(\d{2}):(\d{2})(?:\.(\d{1,9}))?([Zz]|([+-])(\d{2}):(\d{2}))$"
)
RE_SHA = re.compile(r"^(?:[0-9a-f]{40}|[0-9a-f]{64})$")
RE_SAFE_ID = re.compile(r"^[A-Za-z0-9._-]{1,128}$")
RE_PRE_HEAD = re.compile(r"^Checking HEAD ([0-9a-f]{40}|[0-9a-f]{64})$")
RE_PRE_BASE = re.compile(r"^Comparing with base ([0-9a-f]{40}|[0-9a-f]{64})$")
RE_PRE_PASS = re.compile(r"^Checks passed for ([0-9a-f]{40}|[0-9a-f]{64})$")
PRE_BASE_UNAVAILABLE = "Diff base unavailable or not an ancestor; running full local checks."

VALID_EVENTS = frozenset(
    {
        "commitment",
        "review_start",
        "review_end",
        "pre_start",
        "pre_end",
        "editable",
        "first_edit",
        "delivered",
        "quality",
    }
)


class CliUsageError(Exception):
    """CLI argument / usage error (exit code 2)."""


class InputSchemaError(Exception):
    """Journal read, security, schema, or uniqueness conflict error (exit code 1)."""


class _StrictArgumentParser(argparse.ArgumentParser):
    def error(self, message: str) -> None:  # noqa: D401
        raise CliUsageError(message)


def is_strict_int(value: Any) -> bool:
    return isinstance(value, int) and not isinstance(value, bool)


def ns_to_ms(delta_ns: int) -> int:
    """Convert exact nanosecond delta to integer milliseconds using floor division.

    Floor division guarantees:
    - 59_999_999_999 ns -> 59999 ms (never rounds <60s up to 60000 ms)
    - -1 ns -> -1 ms (never hides a negative duration as 0 ms)
    """
    return delta_ns // NS_PER_MS


def parse_rfc3339_ns(value: Any, field: str) -> int:
    if not isinstance(value, str):
        raise InputSchemaError(f"invalid_timestamp:{field}")
    m = RE_RFC3339.match(value)
    if not m:
        raise InputSchemaError(f"invalid_timestamp:{field}")
    year, month, day = int(m.group(1)), int(m.group(2)), int(m.group(3))
    hour, minute, second = int(m.group(4)), int(m.group(5)), int(m.group(6))
    frac = m.group(7) or ""
    tz_raw = m.group(8)
    try:
        datetime(year, month, day, hour, minute, second)
    except ValueError as exc:
        raise InputSchemaError(f"invalid_timestamp:{field}") from exc
    if tz_raw in ("Z", "z"):
        offset_sec = 0
    else:
        sign = 1 if m.group(9) == "+" else -1
        tz_h, tz_m = int(m.group(10)), int(m.group(11))
        if tz_h > 23 or tz_m > 59:
            raise InputSchemaError(f"invalid_timestamp:{field}")
        offset_sec = sign * (tz_h * 3600 + tz_m * 60)
    utc_sec = calendar.timegm((year, month, day, hour, minute, second, 0, 0, 0)) - offset_sec
    frac_ns = int(frac.ljust(9, "0")) if frac else 0
    return utc_sec * NS_PER_SEC + frac_ns


def format_utc_now_rfc3339() -> str:
    now = datetime.now(timezone.utc)
    return now.strftime("%Y-%m-%dT%H:%M:%S.") + f"{now.microsecond:06d}Z"


def validate_safe_id(value: Any, field: str) -> str:
    if not isinstance(value, str) or not RE_SAFE_ID.match(value):
        raise InputSchemaError(f"invalid_identifier:{field}")
    return value


def validate_sha(value: Any, field: str) -> str:
    if not isinstance(value, str) or not RE_SHA.match(value):
        raise InputSchemaError(f"invalid_sha:{field}")
    return value


def validate_branch(value: Any, field: str) -> str:
    if not isinstance(value, str) or not value or len(value) > 256:
        raise InputSchemaError(f"invalid_branch:{field}")
    if any(ord(ch) < 32 or ord(ch) == 127 for ch in value) or value.startswith("-") or ".." in value:
        raise InputSchemaError(f"invalid_branch:{field}")
    return value


def validate_safe_filename(value: Any, field: str) -> str:
    if not isinstance(value, str) or not value or len(value) > 255:
        raise InputSchemaError(f"unsafe_artifact_name:{field}")
    if value in (".", "..") or "/" in value or "\\" in value or "\x00" in value:
        raise InputSchemaError(f"unsafe_artifact_name:{field}")
    if any(ord(ch) < 32 or ord(ch) == 127 for ch in value):
        raise InputSchemaError(f"unsafe_artifact_name:{field}")
    return value


def read_regular_file_nofollow(path: Path, label: str, *, allow_missing: bool) -> bytes | None:
    flags = os.O_RDONLY | getattr(os, "O_NOFOLLOW", 0)
    try:
        fd = os.open(path, flags)
    except FileNotFoundError as exc:
        if allow_missing:
            return None
        raise InputSchemaError(f"file_missing:{label}") from exc
    except OSError as exc:
        if exc.errno == errno.ELOOP:
            raise InputSchemaError(f"unsafe_symlink:{label}") from exc
        raise InputSchemaError(f"file_unreadable:{label}") from exc
    try:
        st = os.fstat(fd)
        if not stat.S_ISREG(st.st_mode):
            raise InputSchemaError(f"unsafe_not_regular_file:{label}")
        chunks: list[bytes] = []
        while True:
            chunk = os.read(fd, 65536)
            if not chunk:
                break
            chunks.append(chunk)
        return b"".join(chunks)
    except InputSchemaError:
        raise
    except OSError as exc:
        raise InputSchemaError(f"file_unreadable:{label}") from exc
    finally:
        os.close(fd)


def validate_event(raw: Any, journal_index: int, line_no: int) -> tuple[dict[str, Any], int, tuple[Any, ...], dict[str, Any]]:
    ctx = f"journal_{journal_index}_line_{line_no}"
    if not isinstance(raw, dict):
        raise InputSchemaError(f"invalid_event_object:{ctx}")
    v = raw.get("v")
    if not is_strict_int(v) or v != SCHEMA_VERSION:
        raise InputSchemaError(f"unsupported_version:{ctx}")
    event = raw.get("event")
    if not isinstance(event, str) or event not in VALID_EVENTS:
        raise InputSchemaError(f"unknown_event:{ctx}")
    goal = validate_safe_id(raw.get("goal"), f"{ctx}.goal")
    at_raw = raw.get("at")
    at_ns = parse_rfc3339_ns(at_raw, f"{ctx}.at")

    normalized: dict[str, Any] = {"v": SCHEMA_VERSION, "goal": goal, "event": event, "at": at_raw}
    canonical: dict[str, Any] = {"v": SCHEMA_VERSION, "goal": goal, "event": event, "at_ns": at_ns}

    def check_allowed_keys(allowed: set[str]) -> None:
        extra = set(raw.keys()) - allowed
        if extra:
            raise InputSchemaError(f"unexpected_fields:{ctx}")

    if event == "commitment":
        check_allowed_keys({"v", "goal", "event", "at", "pair", "arm", "target_branch"})
        pair = raw.get("pair")
        if not is_strict_int(pair) or pair not in (1, 2, 3):
            raise InputSchemaError(f"invalid_pair:{ctx}")
        arm = raw.get("arm")
        if arm not in ("A", "B"):
            raise InputSchemaError(f"invalid_arm:{ctx}")
        target_branch = validate_branch(raw.get("target_branch"), f"{ctx}.target_branch")
        normalized.update({"pair": pair, "arm": arm, "target_branch": target_branch})
        canonical.update({"pair": pair, "arm": arm, "target_branch": target_branch})
        key: tuple[Any, ...] = (goal, event)

    elif event == "review_start":
        check_allowed_keys({"v", "goal", "event", "at", "round", "base", "head", "task", "run"})
        rnd = raw.get("round")
        if not is_strict_int(rnd) or rnd < 1:
            raise InputSchemaError(f"invalid_round:{ctx}")
        base = validate_sha(raw.get("base"), f"{ctx}.base")
        head = validate_sha(raw.get("head"), f"{ctx}.head")
        task = validate_safe_id(raw.get("task"), f"{ctx}.task")
        run = validate_safe_id(raw.get("run"), f"{ctx}.run")
        normalized.update({"round": rnd, "base": base, "head": head, "task": task, "run": run})
        canonical.update({"round": rnd, "base": base, "head": head, "task": task, "run": run})
        key = (goal, event, rnd)

    elif event == "review_end":
        check_allowed_keys({"v", "goal", "event", "at", "round", "rc", "report_file"})
        rnd = raw.get("round")
        if not is_strict_int(rnd) or rnd < 1:
            raise InputSchemaError(f"invalid_round:{ctx}")
        rc = raw.get("rc")
        if not is_strict_int(rc) or rc < 0:
            raise InputSchemaError(f"invalid_rc:{ctx}")
        report_file = validate_safe_filename(raw.get("report_file"), f"{ctx}.report_file")
        normalized.update({"round": rnd, "rc": rc, "report_file": report_file})
        canonical.update({"round": rnd, "rc": rc, "report_file": report_file})
        key = (goal, event, rnd)

    elif event == "pre_start":
        check_allowed_keys({"v", "goal", "event", "at", "round", "attempt", "base", "head"})
        rnd = raw.get("round")
        if not is_strict_int(rnd) or rnd < 1:
            raise InputSchemaError(f"invalid_round:{ctx}")
        attempt = raw.get("attempt")
        if not is_strict_int(attempt) or attempt < 1:
            raise InputSchemaError(f"invalid_attempt:{ctx}")
        base = validate_sha(raw.get("base"), f"{ctx}.base")
        head = validate_sha(raw.get("head"), f"{ctx}.head")
        normalized.update({"round": rnd, "attempt": attempt, "base": base, "head": head})
        canonical.update({"round": rnd, "attempt": attempt, "base": base, "head": head})
        key = (goal, event, attempt)

    elif event == "pre_end":
        check_allowed_keys({"v", "goal", "event", "at", "attempt", "rc", "log_file"})
        attempt = raw.get("attempt")
        if not is_strict_int(attempt) or attempt < 1:
            raise InputSchemaError(f"invalid_attempt:{ctx}")
        rc = raw.get("rc")
        if not is_strict_int(rc) or rc < 0:
            raise InputSchemaError(f"invalid_rc:{ctx}")
        log_file = validate_safe_filename(raw.get("log_file"), f"{ctx}.log_file")
        normalized.update({"attempt": attempt, "rc": rc, "log_file": log_file})
        canonical.update({"attempt": attempt, "rc": rc, "log_file": log_file})
        key = (goal, event, attempt)

    elif event == "editable":
        check_allowed_keys({"v", "goal", "event", "at", "round", "pre_runs"})
        rnd = raw.get("round")
        if not is_strict_int(rnd) or rnd < 1:
            raise InputSchemaError(f"invalid_round:{ctx}")
        pre_runs = raw.get("pre_runs")
        if not is_strict_int(pre_runs) or pre_runs < 0:
            raise InputSchemaError(f"invalid_pre_runs:{ctx}")
        normalized.update({"round": rnd, "pre_runs": pre_runs})
        canonical.update({"round": rnd, "pre_runs": pre_runs})
        key = (goal, event, rnd)

    elif event == "first_edit":
        check_allowed_keys({"v", "goal", "event", "at", "round"})
        rnd = raw.get("round")
        if not is_strict_int(rnd) or rnd < 1:
            raise InputSchemaError(f"invalid_round:{ctx}")
        normalized.update({"round": rnd})
        canonical.update({"round": rnd})
        key = (goal, event, rnd)

    elif event == "delivered":
        check_allowed_keys({"v", "goal", "event", "at", "base", "head", "merge_sha", "owner_wait_ms"})
        base = validate_sha(raw.get("base"), f"{ctx}.base")
        head = validate_sha(raw.get("head"), f"{ctx}.head")
        merge_sha = validate_sha(raw.get("merge_sha"), f"{ctx}.merge_sha")
        owner_wait_ms = raw.get("owner_wait_ms", None)
        if owner_wait_ms is not None and (not is_strict_int(owner_wait_ms) or owner_wait_ms < 0):
            raise InputSchemaError(f"invalid_owner_wait_ms:{ctx}")
        normalized.update({"base": base, "head": head, "merge_sha": merge_sha, "owner_wait_ms": owner_wait_ms})
        canonical.update({"base": base, "head": head, "merge_sha": merge_sha, "owner_wait_ms": owner_wait_ms})
        key = (goal, event)

    else:  # quality
        check_allowed_keys(
            {
                "v",
                "goal",
                "event",
                "at",
                "pre_mr_first_defects",
                "pre_mr_after_review_pass_defects",
                "missed_7d",
                "missed_major",
                "missed_critical",
                "data_loss",
                "duplicate_action",
            }
        )
        pm_first = raw.get("pre_mr_first_defects")
        pm_after = raw.get("pre_mr_after_review_pass_defects")
        if not is_strict_int(pm_first) or pm_first < 0:
            raise InputSchemaError(f"invalid_pre_mr_first_defects:{ctx}")
        if not is_strict_int(pm_after) or pm_after < 0 or pm_after > pm_first:
            raise InputSchemaError(f"invalid_pre_mr_after_review_pass_defects:{ctx}")
        missed_7d = raw.get("missed_7d", None)
        if missed_7d is not None and (not is_strict_int(missed_7d) or missed_7d < 0):
            raise InputSchemaError(f"invalid_missed_7d:{ctx}")
        flags: dict[str, bool] = {}
        for flag_name in ("missed_major", "missed_critical", "data_loss", "duplicate_action"):
            fval = raw.get(flag_name, False)
            if not isinstance(fval, bool):
                raise InputSchemaError(f"invalid_{flag_name}:{ctx}")
            flags[flag_name] = fval
        payload = {
            "pre_mr_first_defects": pm_first,
            "pre_mr_after_review_pass_defects": pm_after,
            "missed_7d": missed_7d,
            **flags,
        }
        normalized.update(payload)
        canonical.update(payload)
        key = (goal, event, at_ns)

    return normalized, at_ns, key, canonical


def load_journals(journal_paths: list[str]) -> list[dict[str, Any]]:
    seen: dict[tuple[Any, ...], tuple[dict[str, Any], dict[str, Any]]] = {}
    for idx, raw_path in enumerate(journal_paths, start=1):
        path = Path(raw_path)
        content_bytes = read_regular_file_nofollow(path, f"journal_{idx}", allow_missing=False)
        assert content_bytes is not None
        try:
            text = content_bytes.decode("utf-8")
        except UnicodeDecodeError as exc:
            raise InputSchemaError(f"invalid_utf8:journal_{idx}") from exc
        parent_dir = path.parent
        for line_no, line in enumerate(text.splitlines(), start=1):
            stripped = line.strip()
            if not stripped:
                continue
            try:
                raw_obj = json.loads(stripped)
            except json.JSONDecodeError as exc:
                raise InputSchemaError(f"invalid_json:journal_{idx}_line_{line_no}") from exc
            normalized, at_ns, key, canonical = validate_event(raw_obj, idx, line_no)
            record = {
                "data": normalized,
                "at_ns": at_ns,
                "key": key,
                "canonical": canonical,
                "source_dir": parent_dir,
            }
            if key in seen:
                prev_canonical, prev_record = seen[key]
                if prev_canonical != canonical:
                    raise InputSchemaError(f"conflicting_duplicate:{normalized['goal']}:{normalized['event']}")
                if normalized["event"] in ("review_end", "pre_end") and prev_record["source_dir"].resolve() != parent_dir.resolve():
                    raise InputSchemaError(f"conflicting_artifact_location:{normalized['goal']}:{normalized['event']}")
                continue
            seen[key] = (canonical, record)
    return [pair[1] for pair in seen.values()]


def parse_review_artifact(
    source_dir: Path,
    filename: str,
    *,
    expected_task: str | None,
    expected_run: str | None,
    start_ns: int | None,
    end_ns: int,
    rc: int,
    duplicate_task_run: bool,
) -> dict[str, Any]:
    issues: list[str] = []
    if duplicate_task_run:
        issues.append("duplicate_task_run")
    if rc not in (0, 1):
        issues.append("review_rc_error")

    raw_bytes = read_regular_file_nofollow(source_dir / filename, "report_file", allow_missing=True)
    if raw_bytes is None:
        issues.append("artifact_missing")
        return {
            "verdict": "error" if rc not in (0, 1) else "unconfirmed",
            "started_ns": None,
            "finished_ns": None,
            "duration_ms": None,
            "gate_passed": None,
            "gating_count": None,
            "sources_expected": None,
            "sources_reported": None,
            "sources_degraded_count": None,
            "issues": sorted(set(issues)),
        }

    try:
        doc = json.loads(raw_bytes.decode("utf-8"))
    except (UnicodeDecodeError, json.JSONDecodeError):
        issues.append("artifact_invalid_json")
        return {
            "verdict": "error" if rc not in (0, 1) else "unconfirmed",
            "started_ns": None,
            "finished_ns": None,
            "duration_ms": None,
            "gate_passed": None,
            "gating_count": None,
            "sources_expected": None,
            "sources_reported": None,
            "sources_degraded_count": None,
            "issues": sorted(set(issues)),
        }

    if not isinstance(doc, dict):
        issues.append("artifact_invalid_schema")
        return {
            "verdict": "error" if rc not in (0, 1) else "unconfirmed",
            "started_ns": None,
            "finished_ns": None,
            "duration_ms": None,
            "gate_passed": None,
            "gating_count": None,
            "sources_expected": None,
            "sources_reported": None,
            "sources_degraded_count": None,
            "issues": sorted(set(issues)),
        }

    scope = doc.get("scope")
    if not isinstance(scope, dict) or not isinstance(scope.get("task"), str) or not isinstance(scope.get("run"), str):
        issues.append("scope_missing")
    elif expected_task is not None and expected_run is not None:
        if scope["task"] != expected_task or scope["run"] != expected_run:
            issues.append("scope_mismatch")

    stats = doc.get("stats")
    started_ns: int | None = None
    finished_ns: int | None = None
    duration_ms: int | None = None
    if not isinstance(stats, dict):
        issues.append("stats_missing")
    else:
        try:
            started_ns = parse_rfc3339_ns(stats.get("started_at"), "stats.started_at")
            finished_ns = parse_rfc3339_ns(stats.get("finished_at"), "stats.finished_at")
        except InputSchemaError:
            issues.append("stats_timestamp_invalid")
            started_ns = None
            finished_ns = None
        else:
            duration_ms = ns_to_ms(finished_ns - started_ns)
            if finished_ns < started_ns:
                issues.append("negative_duration")
            if start_ns is not None and (started_ns < start_ns or finished_ns > end_ns):
                issues.append("stats_outside_run_window")
            elif start_ns is None and finished_ns > end_ns:
                issues.append("stats_outside_run_window")

    gate_passed = doc.get("gate_passed")
    gating_count = doc.get("gating_count")
    if not isinstance(gate_passed, bool):
        gate_passed = None
        issues.append("gate_passed_invalid")
    if not is_strict_int(gating_count) or gating_count < 0:
        gating_count = None
        issues.append("gating_count_invalid")

    sources = doc.get("sources")
    expected_src: int | None = None
    reported_src: int | None = None
    degraded_count: int | None = None
    if not isinstance(sources, dict):
        issues.append("sources_missing")
    else:
        exp = sources.get("expected")
        rep = sources.get("reported")
        deg = sources.get("degraded")
        if is_strict_int(exp):
            expected_src = exp
        if is_strict_int(rep):
            reported_src = rep
        if isinstance(deg, list) and all(isinstance(x, str) for x in deg):
            degraded_count = len(deg)
        else:
            issues.append("sources_degraded_invalid")
        if expected_src is None or reported_src is None or expected_src <= 0 or reported_src != expected_src:
            issues.append("sources_incomplete")
        if degraded_count is not None and degraded_count > 0:
            issues.append("sources_degraded")

    if gate_passed is True and gating_count is not None and gating_count > 0:
        issues.append("inconsistent_verdict")
    elif gate_passed is False and gating_count is not None and gating_count == 0:
        issues.append("inconsistent_verdict")

    unique_issues = sorted(set(issues))
    if "review_rc_error" in unique_issues:
        verdict = "error"
    elif "sources_degraded" in unique_issues:
        verdict = "degraded"
    elif unique_issues or start_ns is None or gate_passed is None or gating_count is None:
        verdict = "unconfirmed"
    elif gate_passed is True and gating_count == 0:
        verdict = "pass"
    elif gate_passed is False and gating_count > 0:
        verdict = "fail"
    else:
        verdict = "unconfirmed"

    return {
        "verdict": verdict,
        "started_ns": started_ns,
        "finished_ns": finished_ns,
        "duration_ms": duration_ms,
        "gate_passed": gate_passed,
        "gating_count": gating_count,
        "sources_expected": expected_src,
        "sources_reported": reported_src,
        "sources_degraded_count": degraded_count,
        "issues": unique_issues,
    }


def parse_pre_mr_artifact(
    source_dir: Path,
    filename: str,
    *,
    expected_base: str | None,
    expected_head: str | None,
    rc: int,
    negative_duration: bool,
) -> tuple[str, list[str]]:
    issues: list[str] = []
    if negative_duration:
        issues.append("negative_duration")
    if rc != 0:
        issues.append("pre_mr_rc_nonzero")

    raw_bytes = read_regular_file_nofollow(source_dir / filename, "log_file", allow_missing=True)
    if raw_bytes is None:
        issues.append("artifact_missing")
        status = "failed" if rc != 0 else "unconfirmed"
        return status, sorted(set(issues))

    try:
        text = raw_bytes.decode("utf-8", errors="replace")
    except Exception:
        issues.append("artifact_unreadable")
        return ("failed" if rc != 0 else "unconfirmed"), sorted(set(issues))

    heads: list[str] = []
    bases: list[str] = []
    passed_heads: list[str] = []
    base_unavailable = False
    for line in text.splitlines():
        m_head = RE_PRE_HEAD.match(line)
        if m_head:
            heads.append(m_head.group(1))
            continue
        m_base = RE_PRE_BASE.match(line)
        if m_base:
            bases.append(m_base.group(1))
            continue
        if line == PRE_BASE_UNAVAILABLE:
            base_unavailable = True
            continue
        m_pass = RE_PRE_PASS.match(line)
        if m_pass:
            passed_heads.append(m_pass.group(1))

    if not heads:
        issues.append("head_marker_missing")
    elif expected_head is not None and (len(set(heads)) != 1 or heads[0] != expected_head):
        issues.append("head_mismatch")

    if base_unavailable or not bases:
        issues.append("base_unconfirmed")
    elif expected_base is not None and (len(set(bases)) != 1 or bases[0] != expected_base):
        issues.append("base_mismatch")

    if rc == 0:
        if not passed_heads:
            issues.append("pass_marker_missing")
        elif expected_head is not None and (len(set(passed_heads)) != 1 or passed_heads[0] != expected_head):
            issues.append("pass_marker_mismatch")

    unique_issues = sorted(set(issues))
    if rc != 0:
        status = "failed"
    elif "base_unconfirmed" in unique_issues and all(
        iss in ("base_unconfirmed",) for iss in unique_issues
    ):
        status = "base_unconfirmed"
    elif unique_issues or expected_head is None or expected_base is None:
        status = "unconfirmed"
    else:
        status = "passed"
    return status, unique_issues


def build_report(records: list[dict[str, Any]]) -> dict[str, Any]:
    # Group records by goal and check pair+arm uniqueness and global (task, run) uniqueness.
    by_goal: dict[str, list[dict[str, Any]]] = {}
    task_run_owners: dict[tuple[str, str], set[tuple[str, int]]] = {}
    pair_arm_owners: dict[tuple[int, str], str] = {}

    for rec in records:
        data = rec["data"]
        goal = data["goal"]
        by_goal.setdefault(goal, []).append(rec)
        if data["event"] == "commitment":
            pa = (data["pair"], data["arm"])
            if pa in pair_arm_owners and pair_arm_owners[pa] != goal:
                raise InputSchemaError(f"duplicate_pair_arm:pair_{data['pair']}_arm_{data['arm']}")
            pair_arm_owners[pa] = goal
        elif data["event"] == "review_start":
            tr = (data["task"], data["run"])
            task_run_owners.setdefault(tr, set()).add((goal, data["round"]))

    duplicate_task_runs = {tr for tr, owners in task_run_owners.items() if len(owners) > 1}

    goals_out: list[dict[str, Any]] = []
    for goal_id in sorted(by_goal.keys()):
        g_recs = by_goal[goal_id]
        commitment: dict[str, Any] | None = None
        delivered: dict[str, Any] | None = None
        review_starts: dict[int, dict[str, Any]] = {}
        review_ends: dict[int, dict[str, Any]] = {}
        pre_starts: dict[int, dict[str, Any]] = {}
        pre_ends: dict[int, dict[str, Any]] = {}
        editables: dict[int, dict[str, Any]] = {}
        first_edits: dict[int, dict[str, Any]] = {}
        qualities: list[dict[str, Any]] = []

        for rec in g_recs:
            ev = rec["data"]["event"]
            if ev == "commitment":
                commitment = rec
            elif ev == "delivered":
                delivered = rec
            elif ev == "review_start":
                review_starts[rec["data"]["round"]] = rec
            elif ev == "review_end":
                review_ends[rec["data"]["round"]] = rec
            elif ev == "pre_start":
                pre_starts[rec["data"]["attempt"]] = rec
            elif ev == "pre_end":
                pre_ends[rec["data"]["attempt"]] = rec
            elif ev == "editable":
                editables[rec["data"]["round"]] = rec
            elif ev == "first_edit":
                first_edits[rec["data"]["round"]] = rec
            elif ev == "quality":
                qualities.append(rec)

        all_rounds = sorted(set(review_starts.keys()) | set(review_ends.keys()))
        reviews_out: list[dict[str, Any]] = []
        seen_review_revs: set[tuple[str, str]] = set()
        same_sha_review_repeats = 0

        for rnd in all_rounds:
            rs = review_starts.get(rnd)
            re_rec = review_ends.get(rnd)
            base = rs["data"]["base"] if rs else None
            head = rs["data"]["head"] if rs else None
            task = rs["data"]["task"] if rs else None
            run = rs["data"]["run"] if rs else None
            is_dup_tr = (task, run) in duplicate_task_runs if (task is not None and run is not None) else False

            if base is not None and head is not None:
                rev_key = (base, head)
                if rev_key in seen_review_revs:
                    same_sha_review_repeats += 1
                else:
                    seen_review_revs.add(rev_key)

            if rs is not None and re_rec is None:
                issues = ["review_unfinished"]
                if is_dup_tr:
                    issues.append("duplicate_task_run")
                reviews_out.append(
                    {
                        "round": rnd,
                        "base": base,
                        "head": head,
                        "task": task,
                        "run": run,
                        "verdict": "unfinished",
                        "rc": None,
                        "duration_ms": None,
                        "notification_wait_ms": None,
                        "gate_passed": None,
                        "gating_count": None,
                        "sources_expected": None,
                        "sources_reported": None,
                        "sources_degraded_count": None,
                        "issues": sorted(issues),
                    }
                )
            else:
                assert re_rec is not None
                parsed = parse_review_artifact(
                    re_rec["source_dir"],
                    re_rec["data"]["report_file"],
                    expected_task=task,
                    expected_run=run,
                    start_ns=rs["at_ns"] if rs else None,
                    end_ns=re_rec["at_ns"],
                    rc=re_rec["data"]["rc"],
                    duplicate_task_run=is_dup_tr,
                )
                issues = list(parsed["issues"])
                if rs is None:
                    issues.append("review_start_missing")
                    if parsed["verdict"] in ("pass", "fail"):
                        parsed["verdict"] = "unconfirmed"
                notif_wait_ms = (
                    ns_to_ms(re_rec["at_ns"] - parsed["finished_ns"])
                    if parsed["finished_ns"] is not None
                    else None
                )
                reviews_out.append(
                    {
                        "round": rnd,
                        "base": base,
                        "head": head,
                        "task": task,
                        "run": run,
                        "verdict": parsed["verdict"],
                        "rc": re_rec["data"]["rc"],
                        "duration_ms": parsed["duration_ms"],
                        "notification_wait_ms": notif_wait_ms,
                        "gate_passed": parsed["gate_passed"],
                        "gating_count": parsed["gating_count"],
                        "sources_expected": parsed["sources_expected"],
                        "sources_reported": parsed["sources_reported"],
                        "sources_degraded_count": parsed["sources_degraded_count"],
                        "issues": sorted(set(issues)),
                    }
                )

        all_attempts = sorted(set(pre_starts.keys()) | set(pre_ends.keys()))
        pre_out: list[dict[str, Any]] = []
        seen_pre_revs: set[tuple[str, str]] = set()
        same_sha_pre_repeats = 0

        for att in all_attempts:
            ps = pre_starts.get(att)
            pe = pre_ends.get(att)
            base = ps["data"]["base"] if ps else None
            head = ps["data"]["head"] if ps else None
            linked_round = ps["data"]["round"] if ps else None

            if base is not None and head is not None:
                rev_key = (base, head)
                if rev_key in seen_pre_revs:
                    same_sha_pre_repeats += 1
                else:
                    seen_pre_revs.add(rev_key)

            extra_issues: list[str] = []
            if ps is not None and linked_round in review_starts:
                rs = review_starts[linked_round]["data"]
                if rs["base"] != base or rs["head"] != head:
                    extra_issues.append("round_revision_mismatch")

            if ps is not None and pe is None:
                pre_out.append(
                    {
                        "attempt": att,
                        "round": linked_round,
                        "base": base,
                        "head": head,
                        "status": "unfinished",
                        "rc": None,
                        "duration_ms": None,
                        "issues": sorted(set(["pre_mr_unfinished", *extra_issues])),
                    }
                )
            else:
                assert pe is not None
                duration_ms: int | None = None
                neg = False
                if ps is not None:
                    delta_ns = pe["at_ns"] - ps["at_ns"]
                    duration_ms = ns_to_ms(delta_ns)
                    neg = delta_ns < 0
                else:
                    extra_issues.append("pre_start_missing")
                status, p_issues = parse_pre_mr_artifact(
                    pe["source_dir"],
                    pe["data"]["log_file"],
                    expected_base=base,
                    expected_head=head,
                    rc=pe["data"]["rc"],
                    negative_duration=neg,
                )
                all_issues = sorted(set([*p_issues, *extra_issues]))
                if status == "passed" and all_issues:
                    status = "unconfirmed"
                pre_out.append(
                    {
                        "attempt": att,
                        "round": linked_round,
                        "base": base,
                        "head": head,
                        "status": status,
                        "rc": pe["data"]["rc"],
                        "duration_ms": duration_ms,
                        "issues": all_issues,
                    }
                )

        # Track revision changes across chronological checks in this goal
        rev_events: list[tuple[int, int, str, str]] = []
        for rnd, rs in review_starts.items():
            rev_events.append((rs["at_ns"], 0, rs["data"]["base"], rs["data"]["head"]))
        for att, ps in pre_starts.items():
            rev_events.append((ps["at_ns"], 1, ps["data"]["base"], ps["data"]["head"]))
        rev_events.sort()
        revision_changes = 0
        prev_rev: tuple[str, str] | None = None
        for _, _, b, h in rev_events:
            cur = (b, h)
            if prev_rev is not None and cur != prev_rev:
                revision_changes += 1
            prev_rev = cur

        review_dur_known = [r["duration_ms"] for r in reviews_out if r["duration_ms"] is not None]
        pre_dur_known = [p["duration_ms"] for p in pre_out if p["duration_ms"] is not None]

        goal_entry = {
            "goal": goal_id,
            "pair": commitment["data"]["pair"] if commitment else None,
            "arm": commitment["data"]["arm"] if commitment else None,
            "target_branch": commitment["data"]["target_branch"] if commitment else None,
            "delivered": delivered is not None,
            "lead_time_ms": (
                ns_to_ms(delivered["at_ns"] - commitment["at_ns"])
                if (delivered is not None and commitment is not None)
                else None
            ),
            "owner_wait_ms": delivered["data"]["owner_wait_ms"] if delivered else None,
            "reviews": reviews_out,
            "pre_mr_attempts": pre_out,
            "check_costs": {
                "review_count": len(reviews_out),
                "review_duration_known_count": len(review_dur_known),
                "review_duration_sum_ms": sum(review_dur_known),
                "pre_mr_count": len(pre_out),
                "pre_mr_duration_known_count": len(pre_dur_known),
                "pre_mr_duration_sum_ms": sum(pre_dur_known),
                "same_sha_review_repeats": same_sha_review_repeats,
                "same_sha_pre_mr_repeats": same_sha_pre_repeats,
                "revision_changes": revision_changes,
            },
        }
        goals_out.append(goal_entry)

    goals_out.sort(
        key=lambda g: (
            g["pair"] if g["pair"] is not None else 999,
            g["arm"] if g["arm"] is not None else "Z",
            g["goal"],
        )
    )
    return {
        "schema_version": SCHEMA_VERSION,
        "delivery_permission_granted": False,
        "goals": goals_out,
    }


def _add_common_stamp_args(parser: argparse.ArgumentParser) -> None:
    parser.add_argument("--goal", required=True)
    parser.add_argument("--at", default=None)


def build_parser() -> argparse.ArgumentParser:
    parser = _StrictArgumentParser(prog="check_order.py", add_help=True)
    sub = parser.add_subparsers(dest="command", required=True)

    p_stamp = sub.add_parser("stamp")
    ev_sub = p_stamp.add_subparsers(dest="event", required=True)

    p_comm = ev_sub.add_parser("commitment")
    _add_common_stamp_args(p_comm)
    p_comm.add_argument("--pair", type=int, required=True)
    p_comm.add_argument("--arm", choices=["A", "B"], required=True)
    p_comm.add_argument("--target-branch", required=True)

    p_rs = ev_sub.add_parser("review_start")
    _add_common_stamp_args(p_rs)
    p_rs.add_argument("--round", type=int, required=True)
    p_rs.add_argument("--base", required=True)
    p_rs.add_argument("--head", required=True)
    p_rs.add_argument("--task", required=True)
    p_rs.add_argument("--run", required=True)

    p_re = ev_sub.add_parser("review_end")
    _add_common_stamp_args(p_re)
    p_re.add_argument("--round", type=int, required=True)
    p_re.add_argument("--rc", type=int, required=True)
    p_re.add_argument("--report-file", required=True)

    p_ps = ev_sub.add_parser("pre_start")
    _add_common_stamp_args(p_ps)
    p_ps.add_argument("--round", type=int, required=True)
    p_ps.add_argument("--attempt", type=int, required=True)
    p_ps.add_argument("--base", required=True)
    p_ps.add_argument("--head", required=True)

    p_pe = ev_sub.add_parser("pre_end")
    _add_common_stamp_args(p_pe)
    p_pe.add_argument("--attempt", type=int, required=True)
    p_pe.add_argument("--rc", type=int, required=True)
    p_pe.add_argument("--log-file", required=True)

    p_ed = ev_sub.add_parser("editable")
    _add_common_stamp_args(p_ed)
    p_ed.add_argument("--round", type=int, required=True)
    p_ed.add_argument("--pre-runs", type=int, required=True)

    p_fe = ev_sub.add_parser("first_edit")
    _add_common_stamp_args(p_fe)
    p_fe.add_argument("--round", type=int, required=True)

    p_del = ev_sub.add_parser("delivered")
    _add_common_stamp_args(p_del)
    p_del.add_argument("--base", required=True)
    p_del.add_argument("--head", required=True)
    p_del.add_argument("--merge-sha", required=True)
    p_del.add_argument("--owner-wait-ms", type=int, default=None)

    p_q = ev_sub.add_parser("quality")
    _add_common_stamp_args(p_q)
    p_q.add_argument("--pre-mr-first-defects", type=int, required=True)
    p_q.add_argument("--pre-mr-after-review-pass-defects", type=int, required=True)
    p_q.add_argument("--missed-7d", type=int, default=None)
    p_q.add_argument("--missed-major", action="store_true")
    p_q.add_argument("--missed-critical", action="store_true")
    p_q.add_argument("--data-loss", action="store_true")
    p_q.add_argument("--duplicate-action", action="store_true")

    p_rep = sub.add_parser("report")
    p_rep.add_argument("journals", nargs="+")

    return parser


def run_stamp(args: argparse.Namespace) -> str:
    at_value = args.at if args.at is not None else format_utc_now_rfc3339()
    event = args.event
    raw: dict[str, Any] = {"v": SCHEMA_VERSION, "goal": args.goal, "event": event, "at": at_value}
    if event == "commitment":
        raw.update({"pair": args.pair, "arm": args.arm, "target_branch": args.target_branch})
    elif event == "review_start":
        raw.update({"round": args.round, "base": args.base, "head": args.head, "task": args.task, "run": args.run})
    elif event == "review_end":
        raw.update({"round": args.round, "rc": args.rc, "report_file": args.report_file})
    elif event == "pre_start":
        raw.update({"round": args.round, "attempt": args.attempt, "base": args.base, "head": args.head})
    elif event == "pre_end":
        raw.update({"attempt": args.attempt, "rc": args.rc, "log_file": args.log_file})
    elif event == "editable":
        raw.update({"round": args.round, "pre_runs": args.pre_runs})
    elif event == "first_edit":
        raw.update({"round": args.round})
    elif event == "delivered":
        raw.update(
            {
                "base": args.base,
                "head": args.head,
                "merge_sha": args.merge_sha,
                "owner_wait_ms": args.owner_wait_ms,
            }
        )
    elif event == "quality":
        raw.update(
            {
                "pre_mr_first_defects": args.pre_mr_first_defects,
                "pre_mr_after_review_pass_defects": args.pre_mr_after_review_pass_defects,
                "missed_7d": args.missed_7d,
                "missed_major": args.missed_major,
                "missed_critical": args.missed_critical,
                "data_loss": args.data_loss,
                "duplicate_action": args.duplicate_action,
            }
        )
    try:
        normalized, _, _, _ = validate_event(raw, 0, 1)
    except InputSchemaError as exc:
        raise CliUsageError(str(exc)) from exc
    return json.dumps(normalized, sort_keys=True, separators=(",", ":"))


def main(argv: list[str] | None = None) -> int:
    parser = build_parser()
    try:
        args = parser.parse_args(argv)
        if args.command == "stamp":
            print(run_stamp(args))
            return 0
        records = load_journals(args.journals)
        report = build_report(records)
        print(json.dumps(report, indent=2, sort_keys=True))
        return 0
    except CliUsageError as exc:
        print(f"usage error: {exc}", file=sys.stderr)
        return 2
    except InputSchemaError as exc:
        print(f"input error: {exc}", file=sys.stderr)
        return 1


if __name__ == "__main__":
    raise SystemExit(main())
