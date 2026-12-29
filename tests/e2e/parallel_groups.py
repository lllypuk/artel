"""Shared supervised parallel group runner for Artel E2E acceptance suites.

Launches each group in its own OS session with parent-owned binary and working
directories, handles SIGINT/SIGTERM and per-group timeouts with bounded SIGTERM
escalation to SIGKILL plus process-group drain, cancels sibling groups on
cancellation or timeout without letting canceled siblings mask an initiating
timeout, and removes all fixture directories only after the entire process
group has exited.
"""
from concurrent.futures import ThreadPoolExecutor, as_completed
import os
from pathlib import Path
import shutil
import signal
import stat
import subprocess
import sys
import tempfile
import threading
import time

DEFAULT_KILL_GRACE_S = 1.5
BIN_NAMES = ("arteld", "artelctl", "arteltui", "artel", "tlsfixture")


def install_child_signal_handlers():
    """Convert SIGINT/SIGTERM into SystemExit so Python finally blocks unwind cleanly."""
    def _on_sig(signum, _frame):
        raise SystemExit(128 + signum)
    signal.signal(signal.SIGINT, _on_sig)
    signal.signal(signal.SIGTERM, _on_sig)


def validate_private_empty_workdir(raw_path: str) -> Path:
    """Validate a caller-supplied --workdir without mutating permissions or overwriting files."""
    normalized = os.path.normpath(raw_path)
    st = os.lstat(normalized)
    if (
        stat.S_ISLNK(st.st_mode)
        or not stat.S_ISDIR(st.st_mode)
        or st.st_uid != os.getuid()
        or stat.S_IMODE(st.st_mode) != 0o700
    ):
        raise SystemExit(f"workdir must be a pre-created private 0700 UID-owned non-symlink directory: {raw_path}")
    if os.listdir(normalized):
        raise SystemExit(f"workdir must be empty: {raw_path}")
    return Path(normalized).resolve()


def group_alive(pgid):
    try:
        os.killpg(pgid, 0)
        return True
    except ProcessLookupError:
        return False
    except PermissionError:
        return True


def clone_bin_dir(src_bin: Path, dst_bin: Path):
    dst_bin.mkdir(mode=0o700, exist_ok=True)
    os.chmod(dst_bin, 0o700)
    for name in BIN_NAMES:
        src = src_bin / name
        if src.is_file():
            dst = dst_bin / name
            try:
                os.link(src, dst)
            except OSError:
                shutil.copy2(src, dst)


def terminate_group(proc, grace_s=DEFAULT_KILL_GRACE_S):
    pgid = proc.pid
    if proc.poll() is not None and not group_alive(pgid):
        return
    try:
        os.killpg(pgid, signal.SIGTERM)
    except OSError:
        if proc.poll() is None:
            try:
                proc.terminate()
            except OSError:
                pass
    deadline = time.monotonic() + grace_s
    while time.monotonic() < deadline:
        if proc.poll() is not None and not group_alive(pgid):
            break
        time.sleep(0.05)
    if proc.poll() is None or group_alive(pgid):
        try:
            os.killpg(pgid, signal.SIGKILL)
        except OSError:
            if proc.poll() is None:
                try:
                    proc.kill()
                except OSError:
                    pass
        try:
            proc.wait(timeout=3.0)
        except subprocess.TimeoutExpired:
            pass
        drain_deadline = time.monotonic() + 1.0
        while group_alive(pgid) and time.monotonic() < drain_deadline:
            time.sleep(0.02)
    else:
        try:
            proc.wait(timeout=3.0)
        except subprocess.TimeoutExpired:
            pass


def run_parallel_groups(
    script_path,
    src_bin: Path,
    groups,
    *,
    timeout_s: float,
    label: str,
    prefix: str,
    timeout_by_group=None,
):
    lock = threading.Lock()
    active_procs = set()
    aborted = threading.Event()
    cancel_sig = [0]
    timed_out_groups = []

    def _on_signal(signum, _frame):
        if cancel_sig[0] == 0:
            cancel_sig[0] = signum
        aborted.set()

    prev_int = signal.signal(signal.SIGINT, _on_signal)
    prev_term = signal.signal(signal.SIGTERM, _on_signal)

    def run_one(group):
        bdir = Path(tempfile.mkdtemp(prefix=f"{prefix}-bin-{group}-")).resolve()
        workdir = Path(tempfile.mkdtemp(prefix=f"{prefix}-work-{group}-")).resolve()
        os.chmod(bdir, 0o700)
        os.chmod(workdir, 0o700)
        proc = None
        try:
            clone_bin_dir(src_bin, bdir)
            child_env = dict(os.environ, ARTEL_TEST_BIN_DIR=str(bdir), TMPDIR=str(workdir))
            with lock:
                if aborted.is_set():
                    return group, 128 + (cancel_sig[0] or signal.SIGTERM), "", False
                proc = subprocess.Popen(
                    [sys.executable, "-B", str(script_path), "--group", group, "--workdir", str(workdir)],
                    env=child_env,
                    stdout=subprocess.PIPE,
                    stderr=subprocess.STDOUT,
                    text=True,
                    start_new_session=True,
                )
                active_procs.add(proc)

            chunks = []

            def _reader():
                if proc.stdout is not None:
                    try:
                        chunks.append(proc.stdout.read())
                    finally:
                        proc.stdout.close()

            rt = threading.Thread(target=_reader, daemon=True)
            rt.start()
            timed_out = False
            grp_timeout = timeout_by_group.get(group, timeout_s) if timeout_by_group else timeout_s
            deadline = time.monotonic() + grp_timeout
            while proc.poll() is None:
                if aborted.is_set():
                    terminate_group(proc)
                    break
                if time.monotonic() >= deadline:
                    timed_out = True
                    with lock:
                        timed_out_groups.append(group)
                    aborted.set()
                    terminate_group(proc)
                    break
                time.sleep(0.05)
            if aborted.is_set() and (proc.poll() is None or group_alive(proc.pid)):
                terminate_group(proc)
            rc = proc.wait()
            if group_alive(proc.pid):
                terminate_group(proc, grace_s=0.5)
            rt.join(timeout=3.0)
            out = "".join(chunks)
            if timed_out:
                out += f"\n{label} --group {group} timed out after {grp_timeout:.1f}s\n"
                rc = 124
            return group, rc, out, timed_out
        finally:
            if proc is not None:
                with lock:
                    active_procs.discard(proc)
                if proc.poll() is None or group_alive(proc.pid):
                    terminate_group(proc)
            shutil.rmtree(bdir, ignore_errors=True)
            shutil.rmtree(workdir, ignore_errors=True)

    results = {}
    try:
        with ThreadPoolExecutor(max_workers=len(groups)) as pool:
            futs = [pool.submit(run_one, g) for g in groups]
            for fut in as_completed(futs):
                group, rc, out, timed_out = fut.result()
                results[group] = (rc, out, timed_out)
    finally:
        with lock:
            remaining = list(active_procs)
        for proc in remaining:
            terminate_group(proc)
        signal.signal(signal.SIGINT, prev_int)
        signal.signal(signal.SIGTERM, prev_term)

    if cancel_sig[0] != 0:
        raise SystemExit(128 + cancel_sig[0])

    # If any group triggered a timeout, report the initiating timeout(s) and return
    # exit code 124 rather than letting a canceled earlier-listed sibling mask it.
    if timed_out_groups:
        for group in groups:
            rc, out, timed_out = results[group]
            if timed_out:
                sys.stderr.write(f"--- FAIL {label} --group {group} (rc=124) ---\n{out}\n")
        for group in groups:
            rc, out, timed_out = results[group]
            if rc != 0 and not timed_out:
                sys.stderr.write(f"--- CANCELED {label} --group {group} (rc={rc}) ---\n{out}\n")
        raise SystemExit(124)

    failed = 0
    for group in groups:
        rc, out, _timed_out = results[group]
        if rc != 0:
            sys.stderr.write(f"--- FAIL {label} --group {group} (rc={rc}) ---\n{out}\n")
            if failed == 0:
                failed = rc
    if failed != 0:
        raise SystemExit(failed)
