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
RE_BRANCH_NAME = re.compile(r"^[A-Za-z0-9._-]+(?:/[A-Za-z0-9._-]+)*$")
RE_PRE_HEAD = re.compile(r"^Checking HEAD ([0-9a-f]{40}|[0-9a-f]{64})$")
RE_PRE_EXPECTED_CLEAN = re.compile(r"^Expected clean HEAD ([0-9a-f]{40}|[0-9a-f]{64})$")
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


class _DuplicateJSONKeyError(ValueError):
    """Raised when a JSON object contains duplicate keys."""


class _StrictArgumentParser(argparse.ArgumentParser):
    def error(self, message: str) -> None:  # noqa: D401
        # Do not echo raw user argument values in diagnostics.
        raise CliUsageError("invalid_cli_arguments")


def is_strict_int(value: Any) -> bool:
    return isinstance(value, int) and not isinstance(value, bool)


def ns_to_ms(delta_ns: int) -> int:
    """Convert exact nanosecond delta to integer milliseconds using floor division.

    Floor division guarantees:
    - 59_999_999_999 ns -> 59999 ms (never rounds <60s up to 60000 ms)
    - -1 ns -> -1 ms (never hides a negative duration as 0 ms)
    """
    return delta_ns // NS_PER_MS


def format_ns_utc_rfc3339(ts_ns: int) -> str:
    """Serialize exact Unix epoch nanoseconds into canonical UTC RFC3339."""
    sec, frac_ns = divmod(ts_ns, NS_PER_SEC)
    dt = datetime.fromtimestamp(sec, tz=timezone.utc)
    base = dt.strftime("%Y-%m-%dT%H:%M:%S")
    if frac_ns == 0:
        return base + "Z"
    frac_str = f"{frac_ns:09d}".rstrip("0")
    return f"{base}.{frac_str}Z"


def _reject_duplicate_json_pairs(pairs: list[tuple[str, Any]]) -> dict[str, Any]:
    obj: dict[str, Any] = {}
    for k, v in pairs:
        if k in obj:
            raise _DuplicateJSONKeyError("duplicate_json_key")
        obj[k] = v
    return obj


def loads_strict_json(text: str) -> Any:
    return json.loads(text, object_pairs_hook=_reject_duplicate_json_pairs)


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
    if not RE_BRANCH_NAME.match(value):
        raise InputSchemaError(f"invalid_branch:{field}")
    if value.startswith("-") or value.startswith(".") or value.endswith(".") or value.endswith(".lock") or ".." in value:
        raise InputSchemaError(f"invalid_branch:{field}")
    for seg in value.split("/"):
        if seg.startswith(".") or seg.endswith(".") or seg.endswith(".lock"):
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
    flags = os.O_RDONLY | getattr(os, "O_NOFOLLOW", 0) | getattr(os, "O_NONBLOCK", 0)
    try:
        fd = os.open(path, flags)
    except FileNotFoundError as exc:
        if allow_missing:
            return None
        raise InputSchemaError(f"file_missing:{label}") from exc
    except OSError as exc:
        if exc.errno == errno.ELOOP:
            raise InputSchemaError(f"unsafe_symlink:{label}") from exc
        if exc.errno in (errno.ENXIO, errno.EISDIR):
            raise InputSchemaError(f"unsafe_not_regular_file:{label}") from exc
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
                raw_obj = loads_strict_json(stripped)
            except (json.JSONDecodeError, ValueError, RecursionError) as exc:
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
            "raw_started_ns": None,
            "raw_finished_ns": None,
            "duration_ms": None,
            "gate_passed": None,
            "gating_count": None,
            "sources_expected": None,
            "sources_reported": None,
            "sources_degraded_count": None,
            "issues": sorted(set(issues)),
        }

    try:
        doc = loads_strict_json(raw_bytes.decode("utf-8"))
    except (UnicodeDecodeError, json.JSONDecodeError, ValueError, RecursionError):
        issues.append("artifact_invalid_json")
        return {
            "verdict": "error" if rc not in (0, 1) else "unconfirmed",
            "started_ns": None,
            "finished_ns": None,
            "raw_started_ns": None,
            "raw_finished_ns": None,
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
            "raw_started_ns": None,
            "raw_finished_ns": None,
            "duration_ms": None,
            "gate_passed": None,
            "gating_count": None,
            "sources_expected": None,
            "sources_reported": None,
            "sources_degraded_count": None,
            "issues": sorted(set(issues)),
        }

    scope = doc.get("scope")
    identity_untrusted = duplicate_task_run
    if not isinstance(scope, dict) or not isinstance(scope.get("task"), str) or not isinstance(scope.get("run"), str):
        issues.append("scope_missing")
        identity_untrusted = True
    elif expected_task is None or expected_run is None:
        identity_untrusted = True
    elif scope["task"] != expected_task or scope["run"] != expected_run:
        issues.append("scope_mismatch")
        identity_untrusted = True

    stats = doc.get("stats")
    parsed_started_ns: int | None = None
    parsed_finished_ns: int | None = None
    started_ns: int | None = None
    finished_ns: int | None = None
    duration_ms: int | None = None
    window_invalid = False
    if not isinstance(stats, dict):
        issues.append("stats_missing")
    else:
        ts_invalid = False
        try:
            parsed_started_ns = parse_rfc3339_ns(stats.get("started_at"), "stats.started_at")
        except InputSchemaError:
            ts_invalid = True
        try:
            parsed_finished_ns = parse_rfc3339_ns(stats.get("finished_at"), "stats.finished_at")
        except InputSchemaError:
            ts_invalid = True
        if ts_invalid:
            issues.append("stats_timestamp_invalid")
        else:
            assert parsed_started_ns is not None and parsed_finished_ns is not None
            started_ns = parsed_started_ns
            finished_ns = parsed_finished_ns
            duration_ms = ns_to_ms(finished_ns - started_ns)
            if finished_ns < started_ns:
                issues.append("negative_duration")
            if start_ns is not None and (started_ns < start_ns or finished_ns > end_ns):
                issues.append("stats_outside_run_window")
                window_invalid = True
            elif start_ns is None and finished_ns > end_ns:
                issues.append("stats_outside_run_window")
                window_invalid = True

    # Keep any valid identity-matched artifact timestamp separately for delivery cutoff / contradiction checks,
    # while still requiring both valid timestamps within window for durations, overlap, and verdicts.
    raw_started_ns = None if identity_untrusted else parsed_started_ns
    raw_finished_ns = None if identity_untrusted else parsed_finished_ns
    if identity_untrusted or window_invalid:
        started_ns = None
        finished_ns = None
        duration_ms = None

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
        "raw_started_ns": raw_started_ns,
        "raw_finished_ns": raw_finished_ns,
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
        return "unconfirmed", sorted(set(issues))

    text = raw_bytes.decode("utf-8", errors="replace")
    heads: list[str] = []
    clean_heads: list[str] = []
    bases: list[str] = []
    passed_heads: list[str] = []
    base_unavailable = False
    for line in text.splitlines():
        m_head = RE_PRE_HEAD.match(line)
        if m_head:
            heads.append(m_head.group(1))
            continue
        m_clean = RE_PRE_EXPECTED_CLEAN.match(line)
        if m_clean:
            clean_heads.append(m_clean.group(1))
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

    if clean_heads:
        if expected_head is not None and (len(set(clean_heads)) != 1 or clean_heads[0] != expected_head):
            issues.append("head_mismatch")
        if rc == 0:
            issues.append("dirty_tree_marker_on_zero_rc")

    if bases:
        if expected_base is not None and (len(set(bases)) != 1 or bases[0] != expected_base):
            issues.append("base_mismatch")
        if base_unavailable:
            issues.append("base_marker_conflict")
    elif base_unavailable or not bases:
        issues.append("base_unconfirmed")

    if rc == 0:
        if not passed_heads:
            issues.append("pass_marker_missing")
        elif expected_head is not None and (len(set(passed_heads)) != 1 or passed_heads[0] != expected_head):
            issues.append("pass_marker_mismatch")
    else:
        if passed_heads:
            issues.append("pass_marker_on_nonzero_rc")
        has_matching_head = expected_head is not None and (
            (len(set(heads)) == 1 and heads[0] == expected_head)
            or (len(set(clean_heads)) == 1 and clean_heads[0] == expected_head)
        )
        if not has_matching_head:
            issues.append("failure_evidence_missing")

    unique_issues = sorted(set(issues))
    has_evidence_or_rev_error = any(
        iss
        in (
            "artifact_missing",
            "head_mismatch",
            "base_mismatch",
            "base_marker_conflict",
            "negative_duration",
            "pass_marker_on_nonzero_rc",
            "failure_evidence_missing",
        )
        for iss in unique_issues
    )
    if rc != 0:
        if expected_head is None or expected_base is None or has_evidence_or_rev_error:
            status = "unconfirmed"
        else:
            status = "failed"
    elif expected_head is None or expected_base is None:
        status = "unconfirmed"
    elif unique_issues == ["base_unconfirmed"]:
        status = "base_unconfirmed"
    elif unique_issues:
        status = "unconfirmed"
    else:
        status = "passed"
    return status, unique_issues


def union_intervals_ns(intervals: list[tuple[int, int]]) -> int:
    """Return total duration in nanoseconds of the union of half-open [start, end) intervals."""
    valid = sorted((s, e) for s, e in intervals if e > s)
    if not valid:
        return 0
    total = 0
    cur_s, cur_e = valid[0]
    for s, e in valid[1:]:
        if s <= cur_e:
            if e > cur_e:
                cur_e = e
        else:
            total += cur_e - cur_s
            cur_s, cur_e = s, e
    total += cur_e - cur_s
    return total


def median_int(values: list[int]) -> int | None:
    if not values:
        return None
    s = sorted(values)
    n = len(s)
    mid = n // 2
    if n % 2 == 1:
        return s[mid]
    return (s[mid - 1] + s[mid]) // 2


def distribution_ms(values: list[int]) -> dict[str, int | None]:
    if not values:
        return {"count": 0, "min_ms": None, "median_ms": None, "max_ms": None}
    s = sorted(values)
    return {
        "count": len(s),
        "min_ms": s[0],
        "median_ms": median_int(s),
        "max_ms": s[-1],
    }


def _evaluate_rejections(
    reviews_meta: list[dict[str, Any]],
    pre_meta: list[dict[str, Any]],
    editables: dict[int, dict[str, Any]],
    first_edits: dict[int, dict[str, Any]],
) -> tuple[list[dict[str, Any]], list[str]]:
    rejections: list[dict[str, Any]] = []
    orphan_issues: list[str] = []
    rejected_rounds: set[int] = set()
    has_orphan_pre_end = any(pm["start_ns"] is None for pm in pre_meta)

    for rm in reviews_meta:
        rnd = rm["round"]
        if rm["verdict"] != "fail":
            continue
        rejected_rounds.add(rnd)
        verdict_ns: int = rm["finished_ns"]
        review_end_ns: int = rm["end_ns"]
        notif_wait_ms = ns_to_ms(review_end_ns - verdict_ns)

        ed_rec = editables.get(rnd)
        fe_rec = first_edits.get(rnd)
        issues: list[str] = []
        contradiction = False
        editable_delay_ms: int | None = None
        pre_mr_blocking_ms: int | None = None
        under_60s: bool | None = None

        if ed_rec is None:
            issues.append("editable_missing")
        else:
            ed_ns: int = ed_rec["at_ns"]
            declared_pre_runs: int = ed_rec["data"]["pre_runs"]
            editable_delay_ns = ed_ns - verdict_ns
            editable_delay_ms = ns_to_ms(editable_delay_ns)

            if ed_ns < verdict_ns:
                issues.append("editable_before_verdict")
                contradiction = True
            if ed_ns < review_end_ns:
                issues.append("editable_before_review_end")
                contradiction = True

            # Always inspect known pre-mr intervals for contradictions independently of count completeness.
            started_by_ed = [pm for pm in pre_meta if pm["start_ns"] is not None and pm["start_ns"] <= ed_ns]
            blocking_unknown = False
            clipped: list[tuple[int, int]] = []

            if has_orphan_pre_end:
                issues.append("pre_start_missing")
                blocking_unknown = True
            if len(started_by_ed) != declared_pre_runs:
                issues.append("pre_runs_mismatch")
                blocking_unknown = True

            for pm in started_by_ed:
                ps_ns: int = pm["start_ns"]
                pe_ns: int | None = pm["end_ns"]
                if pe_ns is None:
                    issues.append("pre_mr_unfinished_at_editable")
                    contradiction = True
                    blocking_unknown = True
                    continue
                if pe_ns < ps_ns:
                    issues.append("pre_mr_negative_duration")
                    contradiction = True
                    blocking_unknown = True
                    continue
                if verdict_ns <= ps_ns < ed_ns:
                    issues.append("pre_mr_started_after_verdict_before_editable")
                if pe_ns > ed_ns:
                    issues.append("pre_mr_running_past_editable")
                    contradiction = True
                lo = max(ps_ns, verdict_ns)
                hi = min(pe_ns, ed_ns)
                if hi > lo:
                    clipped.append((lo, hi))

            if not blocking_unknown and not (ed_ns < verdict_ns):
                pre_mr_blocking_ms = ns_to_ms(union_intervals_ns(clipped))

            if contradiction:
                under_60s = False
            elif pre_mr_blocking_ms is None:
                under_60s = False if editable_delay_ns >= SIXTY_SECONDS_NS else None
            else:
                under_60s = editable_delay_ns < SIXTY_SECONDS_NS

        first_edit_delay_ms: int | None = None
        if fe_rec is not None:
            fe_ns: int = fe_rec["at_ns"]
            first_edit_delay_ms = ns_to_ms(fe_ns - verdict_ns)
            if fe_ns < verdict_ns:
                issues.append("first_edit_before_verdict")
                contradiction = True
            if ed_rec is not None and fe_ns < ed_rec["at_ns"]:
                issues.append("first_edit_before_editable")
                contradiction = True

        if contradiction and ed_rec is not None:
            under_60s = False

        rejections.append(
            {
                "round": rnd,
                "pre_runs_declared": ed_rec["data"]["pre_runs"] if ed_rec else None,
                "notification_wait_ms": notif_wait_ms,
                "editable_delay_ms": editable_delay_ms,
                "pre_mr_blocking_ms": pre_mr_blocking_ms,
                "first_edit_delay_ms": first_edit_delay_ms,
                "under_60s": under_60s,
                "contradiction": contradiction,
                "issues": sorted(set(issues)),
            }
        )

    for rnd in sorted(set(editables.keys()) - rejected_rounds):
        orphan_issues.append(f"editable_without_confirmed_rejection_round_{rnd}")
    for rnd in sorted(set(first_edits.keys()) - rejected_rounds):
        orphan_issues.append(f"first_edit_without_confirmed_rejection_round_{rnd}")

    return rejections, orphan_issues


def _is_strictly_post_delivery(
    start_ns: int | None,
    end_ns: int | None,
    finished_ns: int | None,
    del_ns: int,
    *,
    raw_started_ns: int | None = None,
    raw_finished_ns: int | None = None,
) -> bool:
    """Return True only when a check's known start and all known end/finish/artifact times are strictly after delivery."""
    if start_ns is None or start_ns <= del_ns:
        return False
    for ts in (end_ns, finished_ns, raw_started_ns, raw_finished_ns):
        if ts is not None and ts <= del_ns:
            return False
    return True


def _partition_history_at_delivery(
    delivered: dict[str, Any] | None,
    reviews_meta: list[dict[str, Any]],
    pre_meta: list[dict[str, Any]],
) -> tuple[list[dict[str, Any]], list[dict[str, Any]]]:
    """Separate pre-delivery candidate attempts from checks known to be strictly post-delivery.

    Checks with an unknown start or any timestamp at/before delivery stay in the pre-delivery candidate set.
    """
    if delivered is None:
        return reviews_meta, pre_meta

    del_ns: int = delivered["at_ns"]
    pre_del_reviews = [
        rm
        for rm in reviews_meta
        if not _is_strictly_post_delivery(
            rm["start_ns"],
            rm["end_ns"],
            rm["finished_ns"],
            del_ns,
            raw_started_ns=rm.get("raw_started_ns"),
            raw_finished_ns=rm.get("raw_finished_ns"),
        )
    ]
    pre_del_pre = [
        pm
        for pm in pre_meta
        if not _is_strictly_post_delivery(pm["start_ns"], pm["end_ns"], None, del_ns)
    ]
    return pre_del_reviews, pre_del_pre


def _select_chronological_latest(
    items: list[dict[str, Any]],
    *,
    num_key: str,
    prefix: str,
) -> tuple[dict[str, Any] | None, list[str]]:
    """Select the chronologically latest attempt, flagging missing starts or non-monotonic numbering."""
    issues: list[str] = []
    if not items:
        return None, issues
    if any(it["start_ns"] is None for it in items):
        issues.append(f"{prefix}_order_ambiguous")
        return items[-1], issues

    by_time = sorted(items, key=lambda it: (it["start_ns"], it[num_key]))
    latest_by_time = by_time[-1]
    latest_by_num = max(items, key=lambda it: it[num_key])

    if latest_by_time[num_key] != latest_by_num[num_key]:
        issues.append(f"{prefix}_non_monotonic_numbering")

    # Check if another attempt shares the exact same latest start timestamp.
    same_latest = [it for it in items if it["start_ns"] == latest_by_time["start_ns"]]
    if len(same_latest) > 1:
        issues.append(f"{prefix}_order_ambiguous")

    return latest_by_time, issues


def _evaluate_delivery_evidence(
    delivered: dict[str, Any] | None,
    reviews_meta: list[dict[str, Any]],
    pre_meta: list[dict[str, Any]],
) -> tuple[bool, list[str], dict[str, list[dict[str, Any]]]]:
    post_reviews: list[dict[str, Any]] = []
    post_pre: list[dict[str, Any]] = []
    if delivered is None:
        return False, ["not_delivered"], {"reviews": post_reviews, "pre_mr_attempts": post_pre}

    del_ns: int = delivered["at_ns"]
    del_base: str = delivered["data"]["base"]
    del_head: str = delivered["data"]["head"]
    issues: list[str] = []

    started_by_del_reviews: list[dict[str, Any]] = []
    for rm in reviews_meta:
        s_ns = rm["start_ns"]
        e_ns = rm["end_ns"]
        f_ns = rm["finished_ns"]
        is_post = (
            (s_ns is not None and s_ns > del_ns)
            or (e_ns is not None and e_ns > del_ns)
            or (f_ns is not None and f_ns > del_ns)
        )
        if is_post:
            post_reviews.append(
                {
                    "round": rm["round"],
                    "base": rm["base"],
                    "head": rm["head"],
                    "verdict": rm["verdict"],
                }
            )
        if not _is_strictly_post_delivery(
            s_ns,
            e_ns,
            f_ns,
            del_ns,
            raw_started_ns=rm.get("raw_started_ns"),
            raw_finished_ns=rm.get("raw_finished_ns"),
        ):
            started_by_del_reviews.append(rm)

    latest_rev: dict[str, Any] | None = None
    if not started_by_del_reviews:
        issues.append("delivery_review_missing")
    else:
        latest_rev, rev_ord_issues = _select_chronological_latest(
            started_by_del_reviews, num_key="round", prefix="delivery_review"
        )
        issues.extend(rev_ord_issues)
        assert latest_rev is not None
        if latest_rev["verdict"] != "pass":
            issues.append("delivery_review_not_passed")
        if latest_rev["base"] != del_base or latest_rev["head"] != del_head:
            issues.append("delivery_review_revision_mismatch")
        if (
            latest_rev["end_ns"] is None
            or latest_rev["finished_ns"] is None
            or latest_rev["end_ns"] > del_ns
            or latest_rev["finished_ns"] > del_ns
        ):
            issues.append("delivery_review_finished_after_delivery")
        for rm in started_by_del_reviews:
            if rm["verdict"] == "unfinished" or (rm["end_ns"] is not None and rm["end_ns"] > del_ns):
                issues.append("delivery_review_unfinished_at_delivery")
                break
        for rm in started_by_del_reviews:
            if rm["start_ns"] is not None and rm["end_ns"] is not None and rm["end_ns"] < rm["start_ns"]:
                issues.append("delivery_review_contradictory_interval")
                break
            if rm["start_ns"] is not None and rm["start_ns"] > del_ns:
                issues.append("delivery_review_contradictory_interval")
                break
        if latest_rev["verdict"] == "pass":
            for rm in started_by_del_reviews:
                if rm["round"] == latest_rev["round"] or rm["verdict"] == "pass":
                    continue
                later_end = rm["end_ns"] is not None and latest_rev["end_ns"] is not None and rm["end_ns"] >= latest_rev["end_ns"]
                later_fin = rm["finished_ns"] is not None and latest_rev["finished_ns"] is not None and rm["finished_ns"] >= latest_rev["finished_ns"]
                if later_end or later_fin:
                    issues.append("delivery_review_later_non_pass")
                    break

    started_by_del_pre: list[dict[str, Any]] = []
    for pm in pre_meta:
        s_ns = pm["start_ns"]
        e_ns = pm["end_ns"]
        is_post = (s_ns is not None and s_ns > del_ns) or (e_ns is not None and e_ns > del_ns)
        if is_post:
            post_pre.append(
                {
                    "attempt": pm["attempt"],
                    "round": pm["round"],
                    "base": pm["base"],
                    "head": pm["head"],
                    "status": pm["status"],
                }
            )
        if not _is_strictly_post_delivery(s_ns, e_ns, None, del_ns):
            started_by_del_pre.append(pm)

    latest_pre: dict[str, Any] | None = None
    if not started_by_del_pre:
        issues.append("delivery_pre_mr_missing")
    else:
        latest_pre, pre_ord_issues = _select_chronological_latest(
            started_by_del_pre, num_key="attempt", prefix="delivery_pre_mr"
        )
        issues.extend(pre_ord_issues)
        assert latest_pre is not None
        if latest_pre["status"] != "passed":
            issues.append("delivery_pre_mr_not_passed")
        if latest_pre["base"] != del_base or latest_pre["head"] != del_head:
            issues.append("delivery_pre_mr_revision_mismatch")
        if latest_pre["end_ns"] is None or latest_pre["end_ns"] > del_ns:
            issues.append("delivery_pre_mr_finished_after_delivery")
        for pm in started_by_del_pre:
            if pm["status"] == "unfinished" or (pm["end_ns"] is not None and pm["end_ns"] > del_ns):
                issues.append("delivery_pre_mr_unfinished_at_delivery")
                break
        for pm in started_by_del_pre:
            if pm["start_ns"] is not None and pm["end_ns"] is not None and pm["end_ns"] < pm["start_ns"]:
                issues.append("delivery_pre_mr_contradictory_interval")
                break
            if pm["start_ns"] is not None and pm["start_ns"] > del_ns:
                issues.append("delivery_pre_mr_contradictory_interval")
                break
        if latest_pre["status"] == "passed":
            for pm in started_by_del_pre:
                if pm["attempt"] == latest_pre["attempt"] or pm["status"] == "passed":
                    continue
                if pm["end_ns"] is not None and latest_pre["end_ns"] is not None and pm["end_ns"] >= latest_pre["end_ns"]:
                    issues.append("delivery_pre_mr_later_failure")
                    break

    # Revision-epoch check: neither confirming check may be separated from delivery by an intervening different revision.
    if latest_rev is not None and latest_pre is not None and latest_rev["start_ns"] is not None and latest_pre["start_ns"] is not None:
        all_pre_del_starts: list[tuple[int, str | None, str | None]] = []
        for rm in started_by_del_reviews:
            if rm["start_ns"] is not None:
                all_pre_del_starts.append((rm["start_ns"], rm["base"], rm["head"]))
        for pm in started_by_del_pre:
            if pm["start_ns"] is not None:
                all_pre_del_starts.append((pm["start_ns"], pm["base"], pm["head"]))
        other_rev_starts = [ts for ts, b, h in all_pre_del_starts if (b, h) != (del_base, del_head)]
        if other_rev_starts:
            last_other_ts = max(other_rev_starts)
            if latest_rev["start_ns"] < last_other_ts:
                issues.append("delivery_review_stale_across_revision_change")
            if latest_pre["start_ns"] < last_other_ts:
                issues.append("delivery_pre_mr_stale_across_revision_change")

    unique_issues = sorted(set(issues))
    return (len(unique_issues) == 0), unique_issues, {"reviews": post_reviews, "pre_mr_attempts": post_pre}


def _evaluate_protocol_compliance(
    arm: str | None,
    reviews_meta: list[dict[str, Any]],
    pre_meta: list[dict[str, Any]],
    rejections: list[dict[str, Any]],
    orphan_rejection_issues: list[str],
) -> dict[str, Any]:
    deviations: list[str] = []
    unconfirmed: list[str] = list(orphan_rejection_issues)
    if arm not in ("A", "B"):
        return {
            "status": "unconfirmed",
            "deviations": [],
            "unconfirmed_reasons": sorted(set(["commitment_missing", *unconfirmed])),
        }

    rev_by_round = {rm["round"]: rm for rm in reviews_meta}

    if not reviews_meta:
        unconfirmed.append("no_review_rounds")

    # Every review round and pre-mr attempt in BOTH arms must have a confirmed outcome.
    for rm in reviews_meta:
        if rm["verdict"] not in ("pass", "fail"):
            unconfirmed.append(f"review_unconfirmed_round_{rm['round']}")
    for pm in pre_meta:
        if pm["status"] not in ("passed", "failed"):
            unconfirmed.append(f"pre_mr_unconfirmed_attempt_{pm['attempt']}")

    # Every rejection in BOTH arms must have measured editable_delay and pre_mr_blocking without contradiction.
    for rej in rejections:
        if rej["editable_delay_ms"] is None or rej["pre_mr_blocking_ms"] is None:
            unconfirmed.append(f"rejection_measurement_incomplete_round_{rej['round']}")
        if rej["contradiction"]:
            deviations.append(f"rejection_contradiction_round_{rej['round']}")

    if arm == "A":
        pre_by_round: dict[int, list[dict[str, Any]]] = {}
        orphan_pre: list[dict[str, Any]] = []
        for pm in pre_meta:
            if pm["round"] is None:
                unconfirmed.append(f"pre_start_missing_attempt_{pm['attempt']}")
                orphan_pre.append(pm)
            else:
                pre_by_round.setdefault(pm["round"], []).append(pm)
                rm = rev_by_round.get(pm["round"])
                if rm is None:
                    unconfirmed.append(f"pre_mr_round_missing_{pm['attempt']}")
                elif rm["base"] is None or rm["head"] is None:
                    unconfirmed.append(f"review_start_missing_round_{pm['round']}")
                elif rm["base"] != pm["base"] or rm["head"] != pm["head"]:
                    deviations.append(f"pre_mr_round_revision_mismatch_attempt_{pm['attempt']}")
        for rm in reviews_meta:
            rnd = rm["round"]
            linked = pre_by_round.get(rnd, [])
            if not linked:
                plausible_orphan = any(
                    rm["started_ns"] is None or op["end_ns"] is None or op["end_ns"] > rm["started_ns"]
                    for op in orphan_pre
                )
                if plausible_orphan:
                    unconfirmed.append(f"unlinked_orphan_pre_mr_possible_round_{rnd}")
                else:
                    deviations.append(f"missing_parallel_pre_mr_round_{rnd}")
                continue
            r_start = rm["started_ns"]
            r_end = rm["finished_ns"]
            if r_start is None or r_end is None or r_end <= r_start:
                unconfirmed.append(f"review_timing_unknown_round_{rnd}")
                continue
            # Check EVERY linked attempt so one overlapping attempt cannot mask another non-overlapping/unknown one.
            for pm in linked:
                if pm["start_ns"] is None or pm["end_ns"] is None or pm["end_ns"] <= pm["start_ns"]:
                    unconfirmed.append(f"pre_mr_timing_unknown_attempt_{pm['attempt']}")
                elif min(pm["end_ns"], r_end) <= max(pm["start_ns"], r_start):
                    deviations.append(f"no_overlap_with_review_attempt_{pm['attempt']}")
        for rej in rejections:
            if "pre_mr_started_after_verdict_before_editable" in rej["issues"]:
                deviations.append(f"pre_mr_started_after_verdict_before_editable_round_{rej['round']}")
    else:  # arm == "B"
        all_check_starts: list[tuple[int, str | None, str | None]] = []
        for rm in reviews_meta:
            if rm["start_ns"] is not None:
                all_check_starts.append((rm["start_ns"], rm["base"], rm["head"]))
        for pm in pre_meta:
            if pm["start_ns"] is not None:
                all_check_starts.append((pm["start_ns"], pm["base"], pm["head"]))

        for pm in pre_meta:
            att = pm["attempt"]
            if pm["start_ns"] is None or pm["round"] is None:
                unconfirmed.append(f"pre_start_missing_attempt_{att}")
                continue
            rm = rev_by_round.get(pm["round"])
            if rm is None:
                unconfirmed.append(f"linked_review_missing_attempt_{att}")
                continue
            if rm["verdict"] == "fail":
                deviations.append(f"pre_mr_on_rejected_review_attempt_{att}")
                continue
            if rm["verdict"] != "pass" or rm["end_ns"] is None or rm["start_ns"] is None:
                unconfirmed.append(f"linked_review_not_confirmed_pass_attempt_{att}")
                continue
            if rm["base"] != pm["base"] or rm["head"] != pm["head"]:
                deviations.append(f"pre_mr_round_revision_mismatch_attempt_{att}")
                continue
            if pm["start_ns"] < rm["end_ns"]:
                deviations.append(f"pre_mr_started_before_review_pass_received_attempt_{att}")
                continue
            # Linked review pass must still belong to the current revision epoch at pre_start,
            # must not overlap an open review, and must not be superseded by any non-pass review
            # (whether started earlier or later) that finished/was received at or after the linked pass.
            ps_ns: int = pm["start_ns"]
            intervening_other_rev = any(
                rm["start_ns"] < ts <= ps_ns and (b, h) != (pm["base"], pm["head"])
                for ts, b, h in all_check_starts
            )
            open_or_superseding_review = False
            for other in reviews_meta:
                if other["round"] == rm["round"]:
                    continue
                if other["start_ns"] is not None and other["start_ns"] > ps_ns:
                    continue
                # Any review already started (or startless) that is still open at ps_ns blocks Arm B pre-MR.
                still_open = (
                    other["end_ns"] is None
                    or other["end_ns"] > ps_ns
                    or (other["finished_ns"] is not None and other["finished_ns"] > ps_ns)
                )
                if still_open:
                    open_or_superseding_review = True
                    break
                # Any non-pass review whose start, verdict, or receipt is at/after rm supersedes rm.
                if other["verdict"] != "pass":
                    later_start = other["start_ns"] is not None and other["start_ns"] > rm["start_ns"]
                    later_end = other["end_ns"] is not None and other["end_ns"] >= rm["end_ns"]
                    later_fin = (
                        other["finished_ns"] is not None
                        and rm["finished_ns"] is not None
                        and other["finished_ns"] >= rm["finished_ns"]
                    )
                    if later_start or later_end or later_fin:
                        open_or_superseding_review = True
                        break
            if intervening_other_rev or open_or_superseding_review:
                deviations.append(f"pre_mr_linked_to_superseded_review_attempt_{att}")
            # Sequential Arm B must never overlap a running pre-MR with any review round
            # (including a review that starts while pre-MR is already running).
            pe_ns: int | None = pm["end_ns"]
            for other in reviews_meta:
                if other["round"] == rm["round"]:
                    continue
                rev_starts = [t for t in (other["start_ns"], other["started_ns"]) if t is not None]
                rev_ends = [t for t in (other["end_ns"], other["finished_ns"]) if t is not None]
                if not rev_starts or not rev_ends:
                    continue
                r_lo = min(rev_starts)
                r_hi = max(rev_ends)
                if pe_ns is not None and pe_ns > ps_ns and r_hi > r_lo:
                    if min(pe_ns, r_hi) > max(ps_ns, r_lo):
                        deviations.append(f"pre_mr_overlaps_review_attempt_{att}_round_{other['round']}")
                elif pe_ns is None and r_hi > ps_ns:
                    deviations.append(f"pre_mr_overlaps_review_attempt_{att}_round_{other['round']}")
        for rej in rejections:
            if rej["pre_mr_blocking_ms"] is not None and rej["pre_mr_blocking_ms"] > 0:
                deviations.append(f"pre_mr_blocking_on_b_rejection_round_{rej['round']}")

    deviations = sorted(set(deviations))
    unconfirmed = sorted(set(unconfirmed))
    if deviations:
        status = "violated"
    elif unconfirmed:
        status = "unconfirmed"
    else:
        status = "compliant"
    return {
        "status": status,
        "deviations": deviations,
        "unconfirmed_reasons": unconfirmed,
    }


def _evaluate_quality(
    qualities: list[dict[str, Any]],
    delivered: dict[str, Any] | None,
) -> dict[str, Any]:
    sorted_q = sorted(qualities, key=lambda r: r["at_ns"])
    stop_signals = {
        "missed_major": False,
        "missed_critical": False,
        "data_loss": False,
        "duplicate_action": False,
    }
    for q in sorted_q:
        qd = q["data"]
        for k in stop_signals:
            if qd[k]:
                stop_signals[k] = True
    stop_triggered = any(stop_signals.values())

    if not sorted_q:
        return {
            "observed": False,
            "checked_at": None,
            "pre_mr_first_defects": None,
            "pre_mr_after_review_pass_defects": None,
            "missed_7d": None,
            "window_7d_complete": False,
            "stop_signals": stop_signals,
            "stop_triggered": False,
        }

    latest = sorted_q[-1]
    ld = latest["data"]
    window_7d_complete = (
        delivered is not None
        and latest["at_ns"] >= delivered["at_ns"] + SEVEN_DAYS_NS
        and ld["missed_7d"] is not None
    )
    return {
        "observed": True,
        "checked_at": format_ns_utc_rfc3339(latest["at_ns"]),
        "pre_mr_first_defects": ld["pre_mr_first_defects"],
        "pre_mr_after_review_pass_defects": ld["pre_mr_after_review_pass_defects"],
        "missed_7d": ld["missed_7d"],
        "window_7d_complete": window_7d_complete,
        "stop_signals": stop_signals,
        "stop_triggered": stop_triggered,
    }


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
    goal_lead_time_ns: dict[str, int | None] = {}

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
        reviews_meta: list[dict[str, Any]] = []

        for rnd in all_rounds:
            rs = review_starts.get(rnd)
            re_rec = review_ends.get(rnd)
            base = rs["data"]["base"] if rs else None
            head = rs["data"]["head"] if rs else None
            task = rs["data"]["task"] if rs else None
            run = rs["data"]["run"] if rs else None
            is_dup_tr = (task, run) in duplicate_task_runs if (task is not None and run is not None) else False

            if rs is not None and re_rec is None:
                issues = ["review_unfinished"]
                if is_dup_tr:
                    issues.append("duplicate_task_run")
                rev_entry = {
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
                reviews_out.append(rev_entry)
                reviews_meta.append(
                    {
                        "round": rnd,
                        "base": base,
                        "head": head,
                        "verdict": "unfinished",
                        "start_ns": rs["at_ns"],
                        "end_ns": None,
                        "started_ns": None,
                        "finished_ns": None,
                        "raw_started_ns": None,
                        "raw_finished_ns": None,
                        "duration_ms": None,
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
                rev_entry = {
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
                reviews_out.append(rev_entry)
                reviews_meta.append(
                    {
                        "round": rnd,
                        "base": base,
                        "head": head,
                        "verdict": parsed["verdict"],
                        "start_ns": rs["at_ns"] if rs else None,
                        "end_ns": re_rec["at_ns"],
                        "started_ns": parsed["started_ns"],
                        "finished_ns": parsed["finished_ns"],
                        "raw_started_ns": parsed["raw_started_ns"],
                        "raw_finished_ns": parsed["raw_finished_ns"],
                        "duration_ms": parsed["duration_ms"],
                    }
                )

        all_attempts = sorted(set(pre_starts.keys()) | set(pre_ends.keys()))
        pre_out: list[dict[str, Any]] = []
        pre_meta: list[dict[str, Any]] = []

        for att in all_attempts:
            ps = pre_starts.get(att)
            pe = pre_ends.get(att)
            base = ps["data"]["base"] if ps else None
            head = ps["data"]["head"] if ps else None
            linked_round = ps["data"]["round"] if ps else None

            extra_issues: list[str] = []
            if ps is not None and linked_round in review_starts:
                rs_data = review_starts[linked_round]["data"]
                if rs_data["base"] != base or rs_data["head"] != head:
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
                pre_meta.append(
                    {
                        "attempt": att,
                        "round": linked_round,
                        "base": base,
                        "head": head,
                        "status": "unfinished",
                        "start_ns": ps["at_ns"],
                        "end_ns": None,
                        "duration_ms": None,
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
                if status in ("passed", "failed", "base_unconfirmed") and extra_issues:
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
                pre_meta.append(
                    {
                        "attempt": att,
                        "round": linked_round,
                        "base": base,
                        "head": head,
                        "status": status,
                        "start_ns": ps["at_ns"] if ps else None,
                        "end_ns": pe["at_ns"],
                        "duration_ms": duration_ms,
                    }
                )

        # Partition history at delivery for pilot metrics (rejections, protocol, check costs, first-pass).
        pre_del_reviews, pre_del_pre = _partition_history_at_delivery(delivered, reviews_meta, pre_meta)
        pre_del_round_set = {rm["round"] for rm in pre_del_reviews}
        pre_del_att_set = {pm["attempt"] for pm in pre_del_pre}

        seen_review_revs: set[tuple[str, str]] = set()
        same_sha_review_repeats = 0
        check_intervals_ns: list[tuple[int, int]] = []
        for rm in pre_del_reviews:
            if rm["base"] is not None and rm["head"] is not None:
                rev_key = (rm["base"], rm["head"])
                if rev_key in seen_review_revs:
                    same_sha_review_repeats += 1
                else:
                    seen_review_revs.add(rev_key)
            if rm["started_ns"] is not None and rm["finished_ns"] is not None and rm["finished_ns"] > rm["started_ns"]:
                check_intervals_ns.append((rm["started_ns"], rm["finished_ns"]))

        seen_pre_revs: set[tuple[str, str]] = set()
        same_sha_pre_repeats = 0
        for pm in pre_del_pre:
            if pm["base"] is not None and pm["head"] is not None:
                rev_key = (pm["base"], pm["head"])
                if rev_key in seen_pre_revs:
                    same_sha_pre_repeats += 1
                else:
                    seen_pre_revs.add(rev_key)
            if pm["start_ns"] is not None and pm["end_ns"] is not None and pm["end_ns"] > pm["start_ns"]:
                check_intervals_ns.append((pm["start_ns"], pm["end_ns"]))

        # Revision transitions across chronological pre-delivery checks in this goal
        rev_events: list[tuple[int, int, str, str]] = []
        for rm in pre_del_reviews:
            if rm["start_ns"] is not None and rm["base"] is not None and rm["head"] is not None:
                rev_events.append((rm["start_ns"], 0, rm["base"], rm["head"]))
        for pm in pre_del_pre:
            if pm["start_ns"] is not None and pm["base"] is not None and pm["head"] is not None:
                rev_events.append((pm["start_ns"], 1, pm["base"], pm["head"]))
        rev_events.sort()
        revision_changes = 0
        prev_rev: tuple[str, str] | None = None
        for _, _, b, h in rev_events:
            cur = (b, h)
            if prev_rev is not None and cur != prev_rev:
                revision_changes += 1
            prev_rev = cur

        pre_del_reviews_out = [r for r in reviews_out if r["round"] in pre_del_round_set]
        pre_del_pre_out = [p for p in pre_out if p["attempt"] in pre_del_att_set]

        review_dur_known = [r["duration_ms"] for r in pre_del_reviews_out if r["duration_ms"] is not None and r["duration_ms"] >= 0]
        pre_dur_known = [p["duration_ms"] for p in pre_del_pre_out if p["duration_ms"] is not None and p["duration_ms"] >= 0]
        review_repeat_durs = [r["duration_ms"] for r in pre_del_reviews_out[1:] if r["duration_ms"] is not None and r["duration_ms"] > 0]
        pre_repeat_durs = [p["duration_ms"] for p in pre_del_pre_out[1:] if p["duration_ms"] is not None and p["duration_ms"] > 0]
        calendar_check_union_ms = ns_to_ms(union_intervals_ns(check_intervals_ns))

        # Partition editable/first_edit at delivery so post-delivery timestamps cannot complete pre-delivery rejections.
        if delivered is not None:
            del_ns = delivered["at_ns"]
            pre_del_editables = {r: rec for r, rec in editables.items() if rec["at_ns"] <= del_ns}
            pre_del_first_edits = {r: rec for r, rec in first_edits.items() if rec["at_ns"] <= del_ns}
            post_del_editables = [{"round": r} for r, rec in sorted(editables.items()) if rec["at_ns"] > del_ns]
            post_del_first_edits = [{"round": r} for r, rec in sorted(first_edits.items()) if rec["at_ns"] > del_ns]
        else:
            pre_del_editables = editables
            pre_del_first_edits = first_edits
            post_del_editables = []
            post_del_first_edits = []

        rejections, orphan_rejection_issues = _evaluate_rejections(
            pre_del_reviews, pre_del_pre, pre_del_editables, pre_del_first_edits
        )
        delivery_complete, delivery_issues, post_delivery = _evaluate_delivery_evidence(delivered, reviews_meta, pre_meta)
        if post_del_editables or post_del_first_edits:
            post_delivery["editables"] = post_del_editables
            post_delivery["first_edits"] = post_del_first_edits
        arm = commitment["data"]["arm"] if commitment else None
        protocol = _evaluate_protocol_compliance(arm, pre_del_reviews, pre_del_pre, rejections, orphan_rejection_issues)
        quality = _evaluate_quality(qualities, delivered)

        lead_time_ns: int | None = None
        lead_time_ms: int | None = None
        goal_issues = list(orphan_rejection_issues)
        if commitment is None:
            goal_issues.append("commitment_missing")
        else:
            comm_ns: int = commitment["at_ns"]
            activity_before_comm = False
            for rm in pre_del_reviews:
                if (
                    (rm["start_ns"] is not None and rm["start_ns"] < comm_ns)
                    or (rm["started_ns"] is not None and rm["started_ns"] < comm_ns)
                    or (rm["end_ns"] is not None and rm["end_ns"] < comm_ns)
                ):
                    activity_before_comm = True
                    break
            if not activity_before_comm:
                for pm in pre_del_pre:
                    if (
                        (pm["start_ns"] is not None and pm["start_ns"] < comm_ns)
                        or (pm["end_ns"] is not None and pm["end_ns"] < comm_ns)
                    ):
                        activity_before_comm = True
                        break
            if not activity_before_comm:
                for rec in (*pre_del_editables.values(), *pre_del_first_edits.values()):
                    if rec["at_ns"] < comm_ns:
                        activity_before_comm = True
                        break
            if activity_before_comm:
                goal_issues.append("activity_before_commitment")
        if delivered is not None and commitment is not None:
            lead_time_ns = delivered["at_ns"] - commitment["at_ns"]
            lead_time_ms = ns_to_ms(lead_time_ns)
            if lead_time_ns <= 0:
                goal_issues.append("non_positive_lead_time")
        goal_lead_time_ns[goal_id] = lead_time_ns

        first_pass_review: bool | None = None
        if pre_del_reviews_out:
            r1 = pre_del_reviews_out[0]
            if r1["round"] == 1 and r1["verdict"] == "pass":
                first_pass_review = True
            elif r1["round"] == 1 and r1["verdict"] == "fail":
                first_pass_review = False
        first_pass_clean = (
            first_pass_review is True
            and delivery_complete
            and len(pre_del_reviews_out) == 1
            and len(pre_del_pre_out) == 1
        )

        goal_entry = {
            "goal": goal_id,
            "pair": commitment["data"]["pair"] if commitment else None,
            "arm": arm,
            "target_branch": commitment["data"]["target_branch"] if commitment else None,
            "delivered": delivered is not None,
            "delivered_base": delivered["data"]["base"] if delivered else None,
            "delivered_head": delivered["data"]["head"] if delivered else None,
            "merge_sha": delivered["data"]["merge_sha"] if delivered else None,
            "delivery_evidence_complete": delivery_complete,
            "delivery_evidence_issues": delivery_issues,
            "post_delivery_evidence": post_delivery,
            "lead_time_ms": lead_time_ms,
            "owner_wait_ms": delivered["data"]["owner_wait_ms"] if delivered else None,
            "first_pass_review": first_pass_review,
            "first_pass_clean": first_pass_clean,
            "protocol": protocol,
            "rejections": rejections,
            "quality": quality,
            "reviews": reviews_out,
            "pre_mr_attempts": pre_out,
            "check_costs": {
                "review_count": len(pre_del_reviews_out),
                "review_duration_known_count": len(review_dur_known),
                "review_duration_sum_ms": sum(review_dur_known),
                "review_repeat_time_ms": sum(review_repeat_durs),
                "pre_mr_count": len(pre_del_pre_out),
                "pre_mr_duration_known_count": len(pre_dur_known),
                "pre_mr_duration_sum_ms": sum(pre_dur_known),
                "pre_mr_repeat_time_ms": sum(pre_repeat_durs),
                "repeat_time_ms": sum(review_repeat_durs) + sum(pre_repeat_durs),
                "calendar_check_union_ms": calendar_check_union_ms,
                "same_sha_review_repeats": same_sha_review_repeats,
                "same_sha_pre_mr_repeats": same_sha_pre_repeats,
                "revision_changes": revision_changes,
            },
            "issues": sorted(set(goal_issues)),
        }
        goals_out.append(goal_entry)

    goals_out.sort(
        key=lambda g: (
            g["pair"] if g["pair"] is not None else 999,
            g["arm"] if g["arm"] is not None else "Z",
            g["goal"],
        )
    )

    pairs_out, summary = _build_pairs_and_summary(goals_out, goal_lead_time_ns)
    return {
        "schema_version": SCHEMA_VERSION,
        "delivery_permission_granted": False,
        "goals": goals_out,
        "pairs": pairs_out,
        "summary": summary,
    }


def _build_pairs_and_summary(
    goals_out: list[dict[str, Any]],
    goal_lead_time_ns: dict[str, int | None],
) -> tuple[list[dict[str, Any]], dict[str, Any]]:
    by_pair: dict[int, dict[str, dict[str, Any]]] = {1: {}, 2: {}, 3: {}}
    for g in goals_out:
        if g["pair"] in (1, 2, 3) and g["arm"] in ("A", "B"):
            by_pair[g["pair"]][g["arm"]] = g

    pairs_out: list[dict[str, Any]] = []
    complete_a_ns: list[int] = []
    complete_b_ns: list[int] = []

    for pair_num in (1, 2, 3):
        ga = by_pair[pair_num].get("A")
        gb = by_pair[pair_num].get("B")
        lta_ms = ga["lead_time_ms"] if ga else None
        ltb_ms = gb["lead_time_ms"] if gb else None
        lta_ns = goal_lead_time_ns.get(ga["goal"]) if ga else None
        ltb_ns = goal_lead_time_ns.get(gb["goal"]) if gb else None

        complete_lt = (
            ga is not None
            and gb is not None
            and ga["delivered"]
            and gb["delivered"]
            and ga["delivery_evidence_complete"]
            and gb["delivery_evidence_complete"]
            and not ga["issues"]
            and not gb["issues"]
            and lta_ns is not None
            and ltb_ns is not None
            and lta_ns > 0
            and ltb_ns > 0
        )
        delta_ms: int | None = (ltb_ms - lta_ms) if (complete_lt and lta_ms is not None and ltb_ms is not None) else None
        red_ratio: float | None = None
        red_pct: float | None = None
        if complete_lt:
            assert lta_ns is not None and ltb_ns is not None
            ratio = 1.0 - (ltb_ns / lta_ns)
            red_ratio = round(ratio, 6)
            red_pct = round(ratio * 100.0, 4)
            complete_a_ns.append(lta_ns)
            complete_b_ns.append(ltb_ns)
        pairs_out.append(
            {
                "pair": pair_num,
                "goal_a": ga["goal"] if ga else None,
                "goal_b": gb["goal"] if gb else None,
                "complete_for_lead_time": complete_lt,
                "lead_time_a_ms": lta_ms,
                "lead_time_b_ms": ltb_ms,
                "lead_time_delta_ms": delta_ms,
                "lead_time_reduction_ratio": red_ratio,
                "lead_time_reduction_pct": red_pct,
                "protocol_a": ga["protocol"]["status"] if ga else None,
                "protocol_b": gb["protocol"]["status"] if gb else None,
            }
        )

    pair_count_complete = len(complete_a_ns)
    median_a_ns = median_int(complete_a_ns) if pair_count_complete == 3 else None
    median_b_ns = median_int(complete_b_ns) if pair_count_complete == 3 else None
    median_a_ms = ns_to_ms(median_a_ns) if median_a_ns is not None else None
    median_b_ms = ns_to_ms(median_b_ns) if median_b_ns is not None else None
    overall_ratio: float | None = None
    overall_pct: float | None = None
    meets_20pct_exact: bool | None = None
    if median_a_ns is not None and median_b_ns is not None and median_a_ns > 0:
        ratio = 1.0 - (median_b_ns / median_a_ns)
        overall_ratio = round(ratio, 6)
        overall_pct = round(ratio * 100.0, 4)
        # Exact integer comparison without truncation or display rounding: (1 - B/A) >= 0.20 <=> 5*B <= 4*A.
        meets_20pct_exact = (5 * median_b_ns) <= (4 * median_a_ns)

    rejection_latency_by_arm: dict[str, Any] = {}
    first_pass_by_arm: dict[str, Any] = {}
    repeat_costs_by_arm: dict[str, Any] = {}

    for arm in ("A", "B"):
        arm_goals = [g for g in goals_out if g["arm"] == arm]
        arm_rejs = [r for g in arm_goals for r in g["rejections"]]
        ed_vals = [r["editable_delay_ms"] for r in arm_rejs if r["editable_delay_ms"] is not None]
        blk_vals = [r["pre_mr_blocking_ms"] for r in arm_rejs if r["pre_mr_blocking_ms"] is not None]
        fe_vals = [r["first_edit_delay_ms"] for r in arm_rejs if r["first_edit_delay_ms"] is not None]
        nw_vals = [r["notification_wait_ms"] for r in arm_rejs if r["notification_wait_ms"] is not None]
        under_60_vals = [r["under_60s"] for r in arm_rejs if r["under_60s"] is not None]
        any_contradiction = any(r["contradiction"] for r in arm_rejs)

        if not arm_rejs:
            all_under_60s: bool | None = None
        elif len(under_60_vals) < len(arm_rejs):
            all_under_60s = False if any(v is False for v in under_60_vals) else None
        else:
            all_under_60s = (not any_contradiction) and all(under_60_vals)

        rejection_latency_by_arm[arm] = {
            "rejection_count": len(arm_rejs),
            "editable_measured_count": len(ed_vals),
            "under_60s_count": sum(1 for v in under_60_vals if v is True),
            "all_under_60s": all_under_60s,
            "editable_delay": distribution_ms(ed_vals),
            "pre_mr_blocking": {
                **distribution_ms(blk_vals),
                "sum_ms": sum(blk_vals),
            },
            "first_edit_delay": distribution_ms(fe_vals),
            "notification_wait": distribution_ms(nw_vals),
        }

        fp_reviews = [g for g in arm_goals if g["first_pass_review"] is True]
        fp_clean = [g for g in arm_goals if g["first_pass_clean"] is True]
        fp_clean_lts = [g["lead_time_ms"] for g in fp_clean if g["lead_time_ms"] is not None]
        first_pass_by_arm[arm] = {
            "total_goals": len(arm_goals),
            "review_first_pass_count": len(fp_reviews),
            "clean_first_pass_count": len(fp_clean),
            "median_lead_time_clean_first_pass_ms": median_int(fp_clean_lts),
        }

        repeat_costs_by_arm[arm] = {
            "review_count": sum(g["check_costs"]["review_count"] for g in arm_goals),
            "pre_mr_count": sum(g["check_costs"]["pre_mr_count"] for g in arm_goals),
            "same_sha_review_repeats": sum(g["check_costs"]["same_sha_review_repeats"] for g in arm_goals),
            "same_sha_pre_mr_repeats": sum(g["check_costs"]["same_sha_pre_mr_repeats"] for g in arm_goals),
            "review_duration_sum_ms": sum(g["check_costs"]["review_duration_sum_ms"] for g in arm_goals),
            "pre_mr_duration_sum_ms": sum(g["check_costs"]["pre_mr_duration_sum_ms"] for g in arm_goals),
            "repeat_time_ms": sum(g["check_costs"]["repeat_time_ms"] for g in arm_goals),
            "calendar_check_union_sum_ms": sum(g["check_costs"]["calendar_check_union_ms"] for g in arm_goals),
        }

    total_goals = len(goals_out)
    all_rejections = [r for g in goals_out for r in g["rejections"]]
    stop_reasons: set[str] = set()
    for g in goals_out:
        for k, active in g["quality"]["stop_signals"].items():
            if active:
                stop_reasons.add(k)
    stop_triggered = len(stop_reasons) > 0

    pm_first_vals = [g["quality"]["pre_mr_first_defects"] for g in goals_out if g["quality"]["pre_mr_first_defects"] is not None]
    pm_after_vals = [g["quality"]["pre_mr_after_review_pass_defects"] for g in goals_out if g["quality"]["pre_mr_after_review_pass_defects"] is not None]
    missed_7d_vals = [g["quality"]["missed_7d"] for g in goals_out if g["quality"]["missed_7d"] is not None]
    window_7d_complete_count = sum(1 for g in goals_out if g["quality"]["window_7d_complete"])

    quality_summary = {
        "observed_goals": sum(1 for g in goals_out if g["quality"]["observed"]),
        "total_goals": total_goals,
        "window_7d_complete_count": window_7d_complete_count,
        "total_pre_mr_first_defects": sum(pm_first_vals) if pm_first_vals else None,
        "total_pre_mr_after_review_pass_defects": sum(pm_after_vals) if pm_after_vals else None,
        "total_missed_7d": sum(missed_7d_vals) if missed_7d_vals else None,
        "stop_triggered": stop_triggered,
        "stop_reasons": sorted(stop_reasons),
    }

    coverage = {
        "commitment": {"filled": sum(1 for g in goals_out if g["pair"] is not None), "total": total_goals},
        "delivered": {"filled": sum(1 for g in goals_out if g["delivered"]), "total": total_goals},
        "delivery_evidence_complete": {"filled": sum(1 for g in goals_out if g["delivery_evidence_complete"]), "total": total_goals},
        "owner_wait_ms": {"filled": sum(1 for g in goals_out if g["owner_wait_ms"] is not None), "total": total_goals},
        "protocol_compliant": {"filled": sum(1 for g in goals_out if g["protocol"]["status"] == "compliant"), "total": total_goals},
        "quality_window_7d": {"filled": window_7d_complete_count, "total": total_goals},
        "editable": {"filled": sum(1 for r in all_rejections if r["editable_delay_ms"] is not None), "total": len(all_rejections)},
        "pre_mr_blocking": {"filled": sum(1 for r in all_rejections if r["pre_mr_blocking_ms"] is not None), "total": len(all_rejections)},
        "first_edit": {"filled": sum(1 for r in all_rejections if r["first_edit_delay_ms"] is not None), "total": len(all_rejections)},
    }

    blocking_reasons: list[str] = []
    if stop_triggered:
        blocking_reasons.append("stop_signal_triggered")
    if pair_count_complete < 3:
        blocking_reasons.append("incomplete_pairs")
    if any(g["protocol"]["status"] == "violated" for g in goals_out):
        blocking_reasons.append("protocol_violation")
    if any(g["protocol"]["status"] == "unconfirmed" for g in goals_out):
        blocking_reasons.append("protocol_unconfirmed")
    if total_goals < 6 or any(not g["delivery_evidence_complete"] for g in goals_out):
        blocking_reasons.append("incomplete_delivery_evidence")
    if total_goals < 6 or window_7d_complete_count < total_goals:
        blocking_reasons.append("incomplete_7d_quality_window")
    if any(r["editable_delay_ms"] is None or r["pre_mr_blocking_ms"] is None for r in all_rejections):
        blocking_reasons.append("incomplete_rejection_measurements")
    if any(g["issues"] for g in goals_out):
        blocking_reasons.append("goal_integrity_issues")

    b_rej_stats = rejection_latency_by_arm["B"]
    if b_rej_stats["rejection_count"] == 0:
        blocking_reasons.append("no_measured_b_rejection")
    elif b_rej_stats["all_under_60s"] is None:
        blocking_reasons.append("incomplete_b_rejection_measurements")
    elif b_rej_stats["all_under_60s"] is False:
        blocking_reasons.append("b_editable_not_under_60s")

    if meets_20pct_exact is False:
        blocking_reasons.append("lead_time_reduction_below_20pct")

    blocking_reasons = sorted(set(blocking_reasons))
    insufficient_codes = {
        "incomplete_pairs",
        "protocol_unconfirmed",
        "incomplete_delivery_evidence",
        "incomplete_7d_quality_window",
        "incomplete_rejection_measurements",
        "goal_integrity_issues",
        "no_measured_b_rejection",
        "incomplete_b_rejection_measurements",
    }
    if stop_triggered:
        eval_status = "stop_triggered"
    elif any(code in insufficient_codes for code in blocking_reasons):
        eval_status = "insufficient_data"
    elif blocking_reasons:
        eval_status = "criteria_not_met"
    else:
        eval_status = "criteria_met_for_owner_review"

    summary = {
        "units": {
            "durations": "ms",
            "relative_change": "percent_and_ratio",
        },
        "expected_pairs": 3,
        "pair_count_complete": pair_count_complete,
        "median_lead_time_a_ms": median_a_ms,
        "median_lead_time_b_ms": median_b_ms,
        "lead_time_reduction_ratio": overall_ratio,
        "lead_time_reduction_pct": overall_pct,
        "rejection_latency_by_arm": rejection_latency_by_arm,
        "first_pass_by_arm": first_pass_by_arm,
        "repeat_costs_by_arm": repeat_costs_by_arm,
        "quality_summary": quality_summary,
        "coverage": coverage,
        "evaluation": {
            "status": eval_status,
            "recommendation_owner_decision_required": True,
            "blocking_reasons": blocking_reasons,
        },
    }
    return pairs_out, summary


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
