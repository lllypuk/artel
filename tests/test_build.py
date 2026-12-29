"""Checks for building the daemon, CLI and optional Pi extension."""
import os
from pathlib import Path
import re
import subprocess
import tempfile
import textwrap
import unittest

ROOT = Path(__file__).resolve().parent.parent


def _pid_is_live(pid):
    """Return True only when pid exists and is not a terminated zombie awaiting PID 1 reap."""
    try:
        status = Path("/proc", str(pid), "status").read_text(encoding="utf-8", errors="replace")
    except OSError:
        return False
    for line in status.splitlines():
        if line.startswith("State:"):
            state = line.split(":", 1)[1].strip()
            return not state.startswith(("Z", "X"))
    return True


def run_ci_shell(script, stubs, **variables):
    with tempfile.TemporaryDirectory() as temp_dir:
        temp = Path(temp_dir)
        bash_env = temp / "stubs"
        trace = temp / "trace"
        bash_env.write_text(stubs)
        trace.touch()
        result = subprocess.run(
            ["bash", "-eo", "pipefail"], input=script, cwd=ROOT, text=True,
            capture_output=True, timeout=10,
            env=dict(PATH="/usr/bin:/bin", BASH_ENV=str(bash_env), RUNNER_TEMP=temp_dir,
                     HOME=temp_dir, TMPDIR=temp_dir, TRACE=str(trace), **variables),
        )
        return result, trace.read_text().splitlines()


class BuildTests(unittest.TestCase):
    def test_preflight_failure_exit_codes(self):
        env = dict(os.environ, GOLANGCI_LINT="/nonexistent-artel-lint")
        result = subprocess.run([str(ROOT / "scripts/preflight")], cwd=ROOT, env=env,
                                capture_output=True, text=True, check=False)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("golangci-lint", result.stdout + result.stderr)

    def test_full_check_schedules_required_targets(self):
        result = subprocess.run(
            ["make", "--dry-run", "--no-print-directory", "check"],
            cwd=ROOT, env=dict(os.environ, LC_ALL="C"), capture_output=True, text=True, timeout=10,
        )
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("scripts/run-check", result.stdout)
        dry = subprocess.run(
            ["python3", "-B", str(ROOT / "scripts/run-check"), "--dry-run"],
            cwd=ROOT, env=dict(os.environ, LC_ALL="C"), capture_output=True, text=True, timeout=10,
        )
        self.assertEqual(dry.returncode, 0, dry.stderr)
        scheduled = {line.strip() for line in dry.stdout.splitlines() if line.strip()}
        required = {
            "lint", "build", "py_unit", "test-race", "observer-check",
            "test-e2e", "test-acp-e2e", "test-stats-e2e", "test-notifications-e2e",
            "test-callbacks-e2e", "test-block-reactions-e2e", "test-tui-e2e",
        }
        self.assertEqual(sorted(required - scheduled), [], dry.stdout)
        # Standalone `make test` remains standard Go + Python tests for `make lint test`.
        dry_test = subprocess.run(
            ["make", "--dry-run", "--no-print-directory", "test"],
            cwd=ROOT, env=dict(os.environ, LC_ALL="C"), capture_output=True, text=True, timeout=10,
        )
        self.assertEqual(dry_test.returncode, 0, dry_test.stderr)
        self.assertIn("unittest discover", dry_test.stdout)
        self.assertIn("scripts/run-go-tests", dry_test.stdout)

    def test_run_go_tests_partition_verification_and_runner_contracts(self):
        import importlib.machinery
        import importlib.util

        timing_vars = (
            "ARTEL_RUN_GO_TESTS_WAIT_DELAY_S",
            "ARTEL_RUN_GO_TESTS_KILL_GRACE_S",
            "ARTEL_RUN_GO_TESTS_TIMEOUT_CUSHION_S",
        )
        saved_timing = {k: os.environ.pop(k, None) for k in timing_vars}
        try:
            loader = importlib.machinery.SourceFileLoader("run_go_tests", str(ROOT / "scripts/run-go-tests"))
            spec = importlib.util.spec_from_loader(loader.name, loader)
            mod = importlib.util.module_from_spec(spec)
            loader.exec_module(mod)
        finally:
            for k, v in saved_timing.items():
                if v is not None:
                    os.environ[k] = v

        tests = [f"TestCase{i}" for i in range(25)] + ["ExampleDemo", "FuzzWire"]
        buckets = mod.partition_tests(tests, 4)
        self.assertEqual(len(buckets), 4)
        flattened = [name for b in buckets for name in b]
        self.assertEqual(len(flattened), len(tests))
        self.assertEqual(set(flattened), set(tests))
        self.assertEqual(mod.partition_tests(tests, 1), [tests])
        self.assertEqual(mod.shard_count_for("github.com/lllypuk/artel/internal/store", 355, 20), 16)
        self.assertEqual(mod.shard_count_for("github.com/lllypuk/artel/internal/store", 355, 1), 1)
        self.assertEqual(mod.shard_count_for("github.com/lllypuk/artel/internal/domain", 40, 20), 1)

        regex = mod.build_exact_run_regex(["TestA", "TestA_Extra"])
        self.assertEqual(regex, r"^(TestA|TestA_Extra)$")
        self.assertIsNotNone(re.match(regex, "TestA"))
        self.assertIsNone(re.match(regex, "TestAB"))

        # Execution verification must require every listed Test*/Example*/Fuzz*
        # to report a top-level PASS or SKIP and fail closed on empty matches,
        # missing examples/tests, FAIL lines with rc=0, or unexpected tests.
        ok_out = (
            "=== RUN   TestA\n--- PASS: TestA (0.01s)\n"
            "=== RUN   TestSkip\n--- SKIP: TestSkip (0.00s)\n"
            "=== RUN   ExampleDemo\n--- PASS: ExampleDemo (0.00s)\n"
            "=== RUN   FuzzWire\n--- PASS: FuzzWire (0.01s)\nPASS\n"
        )
        rc, _, completed = mod.verify_shard_execution(
            ["TestA", "TestSkip", "ExampleDemo", "FuzzWire"], 0, ok_out,
        )
        self.assertEqual(rc, 0)
        self.assertEqual(completed, {"TestA", "TestSkip", "ExampleDemo", "FuzzWire"})

        rc_ex, out_ex, _ = mod.verify_shard_execution(
            ["TestA", "TestSkip", "ExampleDemo", "ExampleMissing", "FuzzWire"], 0, ok_out,
        )
        self.assertEqual(rc_ex, 1)
        self.assertIn("ExampleMissing", out_ex)

        rc_fail_zero, out_fail_zero, _ = mod.verify_shard_execution(
            ["TestA"], 0, "=== RUN   TestA\n--- FAIL: TestA (0.00s)\nPASS\n",
        )
        self.assertEqual(rc_fail_zero, 1)
        self.assertIn("failed tests despite exit 0", out_fail_zero)

        rc_warn, out_warn, _ = mod.verify_shard_execution(
            ["TestA"], 0, "testing: warning: no tests to run\nPASS\n",
        )
        self.assertEqual(rc_warn, 1)
        self.assertIn("matched zero tests", out_warn)

        # Invalid ARTEL_TEST_WORKERS must fail with exit code 2 instead of
        # silently falling back to full parallel execution.
        for bad_workers in ("0", "-1", "1x"):
            with self.subTest(bad_workers=bad_workers):
                res_bad = subprocess.run(
                    ["python3", "-B", str(ROOT / "scripts/run-go-tests"), "./..."],
                    cwd=ROOT, env=dict(os.environ, ARTEL_TEST_WORKERS=bad_workers),
                    capture_output=True, text=True, timeout=10, check=False,
                )
                self.assertEqual(res_bad.returncode, 2, res_bad.stdout + res_bad.stderr)
                self.assertIn("ARTEL_TEST_WORKERS", res_bad.stderr)

        # End-to-end smoke of scripts/run-go-tests with a stubbed `go` binary verifying:
        # -race propagation to `go list`, testless `go test`, and `go test -c`,
        # ARTEL_TEST_WORKERS=1 sequential `-p=1 -parallel=1`, vet failure on testless
        # packages, external timeout + leaked-pipe WaitDelay, and SIGTERM cancellation
        # during compilation.
        with tempfile.TemporaryDirectory() as temp_dir:
            temp = Path(temp_dir)
            pkg_store = temp / "pkg-store"
            pkg_notest = temp / "pkg-notest"
            pkg_store.mkdir()
            pkg_notest.mkdir()
            trace = temp / "go-trace.log"
            fake_bin = temp / "bin"
            fake_bin.mkdir()
            fake_go = fake_bin / "go"
            stub_template = textwrap.dedent("""\
                #!/usr/bin/env python3
                import os, re, subprocess, sys, time
                from pathlib import Path
                tests = __TESTS__
                if "-test.list" in sys.argv:
                    for t in tests:
                        print(t)
                    sys.exit(0)
                if os.environ.get("STUB_ASSERT_NO_AMBIENT_CACHE") == "1":
                    for leaked in ("ARTEL_TEST_BIN_DIR", "ARTEL_TEST_BIN_CACHE", "ARTEL_TEST_BLANK_DB", "ARTEL_TEST_BLANK_DB_SHA256", "ARTEL_GENERATE_BLANK_DB"):
                        if os.environ.get(leaked):
                            sys.stderr.write(f"leaked ambient var: {leaked}={os.environ[leaked]}\\n")
                            sys.exit(1)
                pat = sys.argv[sys.argv.index("-test.run") + 1]
                rx = re.compile(pat)
                matched = [t for t in tests if rx.match(t)]
                mode = os.environ.get("STUB_MODE", "")
                if mode == "hang":
                    hang_dir = os.environ.get("STUB_HANG_DIR")
                    if hang_dir:
                        Path(hang_dir, f"pid-{os.getpid()}").write_text(str(os.getpid()))
                    time.sleep(30)
                if mode == "leak-pipe" and "TestStub0" in matched:
                    child = subprocess.Popen(["sleep", "30"], stdout=sys.stdout, stderr=sys.stderr)
                    pid_file = os.environ.get("STUB_LEAK_PID")
                    if pid_file:
                        Path(pid_file).write_text(str(child.pid))
                omit = os.environ.get("STUB_OMIT", "")
                fail = os.environ.get("STUB_FAIL", "")
                for t in matched:
                    if t == omit:
                        continue
                    print(f"=== RUN   {t}")
                    if t == fail:
                        print(f"--- FAIL: {t} (0.00s)")
                        print("FAIL")
                        sys.exit(1)
                    print(f"--- PASS: {t} (0.00s)")
                print("PASS", flush=True)
                if mode == "eof-then-exit" and "TestStub0" in matched:
                    os.close(1)
                    os.close(2)
                    time.sleep(0.25)
            """)
            fake_go.write_text(textwrap.dedent(f"""\
                #!/usr/bin/env python3
                import os, stat, sys, time
                from pathlib import Path
                trace = Path({str(trace)!r})
                with trace.open("a") as fh:
                    fh.write(" ".join(sys.argv[1:]) + "\\n")
                args = sys.argv[1:]
                if args and args[0] == "list":
                    print("github.com/lllypuk/artel/internal/store\\t{pkg_store}\\t1\\t0")
                    print("github.com/lllypuk/artel/internal/jsonwire\\t{pkg_notest}\\t0\\t0")
                    sys.exit(0)
                if args and args[0] == "test" and "-c" not in args:
                    expect_fixture = os.environ.get("STUB_EXPECT_FIXTURE_ENV", "")
                    if expect_fixture:
                        want_bc, want_db, want_sha = expect_fixture.split("|", 2)
                        got = (
                            os.environ.get("ARTEL_TEST_BIN_CACHE", ""),
                            os.environ.get("ARTEL_TEST_BLANK_DB", ""),
                            os.environ.get("ARTEL_TEST_BLANK_DB_SHA256", ""),
                        )
                        if got != (want_bc, want_db, want_sha):
                            sys.stderr.write(f"serial fixture env mismatch: got={{got!r}} want={{(want_bc, want_db, want_sha)!r}}\\n")
                            sys.exit(1)
                    sleep_s = float(os.environ.get("STUB_SERIAL_SLEEP", "0"))
                    if sleep_s > 0:
                        time.sleep(sleep_s)
                    if os.environ.get("STUB_VET_FAIL") == "1":
                        sys.stderr.write("vet: testless package diagnostic\\n")
                        sys.exit(1)
                    print("?   \\tgithub.com/lllypuk/artel/internal/jsonwire\\t[no test files]")
                    sys.exit(0)
                if args and args[0] == "test" and "-c" in args:
                    block_file = os.environ.get("STUB_COMPILE_BLOCK_PID")
                    if block_file:
                        Path(block_file).write_text(str(os.getpid()))
                        time.sleep(30)
                    out_path = Path(args[args.index("-o") + 1])
                    test_count = int(os.environ.get("STUB_TEST_COUNT", "12"))
                    tests = [f"TestStub{{i}}" for i in range(test_count)]
                    stub = {stub_template!r}.replace("__TESTS__", repr(tests))
                    out_path.write_text(stub)
                    out_path.chmod(out_path.stat().st_mode | stat.S_IXUSR)
                    sys.exit(0)
                sys.exit(2)
            """))
            fake_go.chmod(0o755)
            base_env = dict(
                os.environ,
                PATH=f"{fake_bin}:/usr/bin:/bin",
                ARTEL_RUN_GO_TESTS_WAIT_DELAY_S="0.25",
                ARTEL_RUN_GO_TESTS_KILL_GRACE_S="0.2",
                ARTEL_RUN_GO_TESTS_TIMEOUT_CUSHION_S="0.2",
            )
            base_env.pop("ARTEL_TEST_WORKERS", None)
            self.assertEqual(mod.PIPE_WAIT_DELAY_S, 2.0)
            self.assertEqual(mod.KILL_GRACE_S, 2.0)
            os.environ["_ARTEL_TEST_GOOD_FLOAT"] = "0.75"
            try:
                self.assertEqual(mod._positive_finite_float_env("_ARTEL_TEST_GOOD_FLOAT", 2.0), 0.75)
            finally:
                os.environ.pop("_ARTEL_TEST_GOOD_FLOAT", None)
            for bad_float in ("inf", "-inf", "nan", "-0.5", "not-a-float"):
                os.environ["_ARTEL_TEST_BAD_FLOAT"] = bad_float
                try:
                    self.assertEqual(mod._positive_finite_float_env("_ARTEL_TEST_BAD_FLOAT", 2.0), 2.0, bad_float)
                finally:
                    os.environ.pop("_ARTEL_TEST_BAD_FLOAT", None)

            # Ambient cache/template/generator env vars must be scrubbed and never touch sentinel files.
            gen_sentinel = temp / "generate-sentinel.sqlite"
            gen_sentinel.write_text("keep-me")
            res_scrub = subprocess.run(
                ["python3", "-B", str(ROOT / "scripts/run-go-tests"), "--workers", "2", "./..."],
                cwd=ROOT,
                env=dict(
                    base_env,
                    STUB_ASSERT_NO_AMBIENT_CACHE="1",
                    ARTEL_GENERATE_BLANK_DB=str(gen_sentinel),
                    ARTEL_TEST_BIN_CACHE=str(temp / "poison-cache"),
                    ARTEL_TEST_BLANK_DB=str(temp / "poison-blank.sqlite"),
                    ARTEL_TEST_BLANK_DB_SHA256="0" * 64,
                ),
                capture_output=True, text=True, timeout=15, check=False,
            )
            self.assertEqual(res_scrub.returncode, 0, res_scrub.stdout + res_scrub.stderr)
            self.assertEqual(gen_sentinel.read_text(), "keep-me")

            res_ok = subprocess.run(
                ["python3", "-B", str(ROOT / "scripts/run-go-tests"), "--race", "--workers", "2", "./..."],
                cwd=ROOT, env=base_env, capture_output=True, text=True, timeout=15, check=False,
            )
            self.assertEqual(res_ok.returncode, 0, res_ok.stdout + res_ok.stderr)
            self.assertIn("2 shards, 12 tests", res_ok.stdout)
            trace_lines = trace.read_text().splitlines()
            self.assertTrue(any(line.startswith("list -race ") for line in trace_lines), trace_lines)
            self.assertTrue(
                any(line.startswith("test -count=1 ") and "-race" in line and "jsonwire" in line for line in trace_lines),
                trace_lines,
            )
            self.assertTrue(any(line.startswith("test -race -c ") for line in trace_lines), trace_lines)
            # Independent exact allowlist: ONLY third-party modernc.org transpiled-C SQLite runtime
            # packages may opt out of -race; Artel packages and stdlib must remain 100% instrumented.
            allowed_no_race = {
                "modernc.org/sqlite/lib",
                "modernc.org/libc",
                "modernc.org/memory",
            }

            def assert_exact_race_gcflags(cmd_line):
                tokens = cmd_line.split()
                self.assertIn("-race", tokens, cmd_line)
                gcflags = []
                idx = 0
                while idx < len(tokens):
                    tok = tokens[idx]
                    if tok.startswith("-gcflags="):
                        gcflags.append(tok[len("-gcflags="):])
                    elif tok == "-gcflags" and idx + 1 < len(tokens):
                        idx += 1
                        gcflags.append(tokens[idx])
                    idx += 1
                self.assertEqual(len(gcflags), len(allowed_no_race), cmd_line)
                seen_pkgs = set()
                for spec in gcflags:
                    pkg_pat, eq, flag_val = spec.partition("=")
                    self.assertEqual(eq, "=", cmd_line)
                    self.assertEqual(flag_val, "-race=false", cmd_line)
                    self.assertIn(pkg_pat, allowed_no_race, cmd_line)
                    seen_pkgs.add(pkg_pat)
                self.assertEqual(seen_pkgs, allowed_no_race, cmd_line)

            compile_race_lines = [line for line in trace_lines if line.startswith("test -race -c ")]
            testless_race_lines = [line for line in trace_lines if line.startswith("test -count=1 ") and "-race" in line.split()]
            self.assertTrue(compile_race_lines, trace_lines)
            self.assertTrue(testless_race_lines, trace_lines)
            for line in [*compile_race_lines, *testless_race_lines]:
                assert_exact_race_gcflags(line)
            self.assertFalse(any(line.startswith("build ") for line in trace_lines), trace_lines)

            # Single-worker --race fallback must enforce the same exact allowlist.
            trace.write_text("")
            res_seq_race = subprocess.run(
                ["python3", "-B", str(ROOT / "scripts/run-go-tests"), "--race", "./..."],
                cwd=ROOT, env=dict(base_env, ARTEL_TEST_WORKERS="1"),
                capture_output=True, text=True, timeout=15, check=False,
            )
            self.assertEqual(res_seq_race.returncode, 0, res_seq_race.stdout + res_seq_race.stderr)
            seq_race_lines = trace.read_text().splitlines()
            self.assertEqual(len(seq_race_lines), 1, seq_race_lines)
            assert_exact_race_gcflags(seq_race_lines[0])

            # Single-worker fallback enforces sequential `-p=1 -parallel=1`, creates
            # a runner-owned fixture cache, and lets `go test` manage per-package
            # timeouts instead of applying one shard watchdog across the serial run.
            trace.write_text("")
            res_seq = subprocess.run(
                ["python3", "-B", str(ROOT / "scripts/run-go-tests"), "--timeout", "100ms", "./..."],
                cwd=ROOT, env=dict(base_env, ARTEL_TEST_WORKERS="1", STUB_SERIAL_SLEEP="0.45"),
                capture_output=True, text=True, timeout=15, check=False,
            )
            self.assertEqual(res_seq.returncode, 0, res_seq.stdout + res_seq.stderr)
            seq_lines = trace.read_text().splitlines()
            self.assertEqual(len(seq_lines), 1, seq_lines)
            self.assertIn("-p=1", seq_lines[0])
            self.assertIn("-parallel=1", seq_lines[0])
            self.assertNotIn("-gcflags=", seq_lines[0])

            # Single-worker fallback must also forward explicit --bin-cache / --blank-db / --blank-db-sha256.
            good_cli_cache = temp / "good-cli-cache"
            good_cli_cache.mkdir(mode=0o700)
            good_cli_cache.chmod(0o700)
            for name in ("arteld", "artelctl", "arteltui", "artel", "tlsfixture"):
                bp = good_cli_cache / name
                bp.write_text("bin")
                bp.chmod(0o700)
            explicit_blank = str(temp / "explicit-blank.sqlite")
            explicit_sha = "a" * 64
            res_seq_fx = subprocess.run(
                [
                    "python3", "-B", str(ROOT / "scripts/run-go-tests"),
                    "--bin-cache", str(good_cli_cache),
                    "--blank-db", explicit_blank,
                    "--blank-db-sha256", explicit_sha,
                    "./...",
                ],
                cwd=ROOT,
                env=dict(
                    base_env,
                    ARTEL_TEST_WORKERS="1",
                    STUB_EXPECT_FIXTURE_ENV=f"{good_cli_cache}|{explicit_blank}|{explicit_sha}",
                ),
                capture_output=True, text=True, timeout=15, check=False,
            )
            self.assertEqual(res_seq_fx.returncode, 0, res_seq_fx.stdout + res_seq_fx.stderr)

            # --bin-cache with non-0700 directory must fail closed with exit code 2.
            bad_cli_cache = temp / "bad-cli-cache"
            bad_cli_cache.mkdir(mode=0o755)
            bad_cli_cache.chmod(0o755)
            res_bad_bc = subprocess.run(
                ["python3", "-B", str(ROOT / "scripts/run-go-tests"), "--bin-cache", str(bad_cli_cache), "./..."],
                cwd=ROOT, env=base_env, capture_output=True, text=True, timeout=10, check=False,
            )
            self.assertEqual(res_bad_bc.returncode, 2, res_bad_bc.stdout + res_bad_bc.stderr)

            # Normal output EOF before process teardown must not kill a healthy shard.
            res_eof = subprocess.run(
                ["python3", "-B", str(ROOT / "scripts/run-go-tests"), "--workers", "2", "./..."],
                cwd=ROOT, env=dict(base_env, STUB_MODE="eof-then-exit"),
                capture_output=True, text=True, timeout=15, check=False,
            )
            self.assertEqual(res_eof.returncode, 0, res_eof.stdout + res_eof.stderr)

            # Testless package vet failure fails closed.
            res_vet = subprocess.run(
                ["python3", "-B", str(ROOT / "scripts/run-go-tests"), "--workers", "2", "./..."],
                cwd=ROOT, env=dict(base_env, STUB_VET_FAIL="1"),
                capture_output=True, text=True, timeout=15, check=False,
            )
            self.assertNotEqual(res_vet.returncode, 0)
            self.assertIn("vet: testless package diagnostic", res_vet.stderr)

            res_fail = subprocess.run(
                ["python3", "-B", str(ROOT / "scripts/run-go-tests"), "--workers", "2", "./..."],
                cwd=ROOT, env=dict(base_env, STUB_FAIL="TestStub7"),
                capture_output=True, text=True, timeout=15, check=False,
            )
            self.assertNotEqual(res_fail.returncode, 0)
            self.assertIn("FAIL: TestStub7", res_fail.stderr)

            res_omit = subprocess.run(
                ["python3", "-B", str(ROOT / "scripts/run-go-tests"), "--workers", "2", "./..."],
                cwd=ROOT, env=dict(base_env, STUB_OMIT="TestStub3"),
                capture_output=True, text=True, timeout=15, check=False,
            )
            self.assertNotEqual(res_omit.returncode, 0)
            self.assertIn("TestStub3", res_omit.stderr)

            # External shard deadline kills binaries that ignore -test.timeout.
            res_hang = subprocess.run(
                ["python3", "-B", str(ROOT / "scripts/run-go-tests"), "--workers", "2", "--timeout", "200ms", "./..."],
                cwd=ROOT, env=dict(base_env, STUB_MODE="hang"),
                capture_output=True, text=True, timeout=15, check=False,
            )
            self.assertNotEqual(res_hang.returncode, 0)
            self.assertIn("external deadline", res_hang.stderr)

            # WaitDelay bounds output draining when a leaked grandchild holds stdout open.
            res_leak = subprocess.run(
                ["python3", "-B", str(ROOT / "scripts/run-go-tests"), "--workers", "2", "./..."],
                cwd=ROOT, env=dict(base_env, STUB_MODE="leak-pipe"),
                capture_output=True, text=True, timeout=15, check=False,
            )
            self.assertNotEqual(res_leak.returncode, 0)
            self.assertIn("WaitDelay", res_leak.stderr)

            # Cancelling during WaitDelay pipe drain must still kill the leaked child.
            import signal
            import time
            leak_pid_file = temp / "leak.pid"
            with subprocess.Popen(
                ["python3", "-B", str(ROOT / "scripts/run-go-tests"), "--workers", "2", "./..."],
                cwd=ROOT, env=dict(base_env, STUB_MODE="leak-pipe", STUB_LEAK_PID=str(leak_pid_file)),
                stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True,
            ) as proc:
                try:
                    deadline = time.monotonic() + 10.0
                    while not leak_pid_file.exists() and time.monotonic() < deadline:
                        time.sleep(0.05)
                    self.assertTrue(leak_pid_file.exists(), "leaked pipe child did not start")
                    leak_pid = int(leak_pid_file.read_text().strip())
                    time.sleep(0.15)
                    proc.send_signal(signal.SIGTERM)
                    proc.wait(timeout=10)
                    self.assertEqual(proc.returncode, 128 + signal.SIGTERM)
                    self.assertFalse(_pid_is_live(leak_pid), "leaked child survived SIGTERM during WaitDelay")
                finally:
                    if proc.poll() is None:
                        proc.kill()
                        proc.wait(timeout=5)

            # SIGTERM while additional shards remain queued (4 shards on 2 workers) must exit
            # promptly with signal status without deadlocking the results collector.
            hang_dir = temp / "hang-markers"
            hang_dir.mkdir(mode=0o700)
            with subprocess.Popen(
                ["python3", "-B", str(ROOT / "scripts/run-go-tests"), "--workers", "2", "./..."],
                cwd=ROOT,
                env=dict(base_env, STUB_MODE="hang", STUB_TEST_COUNT="20", STUB_HANG_DIR=str(hang_dir)),
                stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True,
            ) as proc:
                try:
                    # Wait until BOTH workers have genuinely entered their hanging shards
                    # so the remaining 2 of 4 shards are provably queued when SIGTERM arrives.
                    deadline = time.monotonic() + 10.0
                    while len(list(hang_dir.iterdir())) < 2 and time.monotonic() < deadline:
                        time.sleep(0.05)
                    markers = list(hang_dir.iterdir())
                    self.assertGreaterEqual(len(markers), 2, "workers did not enter hanging shards")
                    shard_pids = [int(m.read_text().strip()) for m in markers]
                    proc.send_signal(signal.SIGTERM)
                    proc.wait(timeout=10)
                    self.assertEqual(proc.returncode, 128 + signal.SIGTERM)
                    for spid in shard_pids:
                        self.assertFalse(_pid_is_live(spid), f"hanging shard {spid} survived SIGTERM")
                finally:
                    if proc.poll() is None:
                        proc.kill()
                        proc.wait(timeout=5)

            # SIGTERM during compilation terminates and reaps the active compiler stub.
            pid_file = temp / "compile.pid"
            with subprocess.Popen(
                ["python3", "-B", str(ROOT / "scripts/run-go-tests"), "--workers", "2", "./..."],
                cwd=ROOT, env=dict(base_env, STUB_COMPILE_BLOCK_PID=str(pid_file)),
                stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True,
            ) as proc:
                try:
                    deadline = time.monotonic() + 10.0
                    while not pid_file.exists() and time.monotonic() < deadline:
                        time.sleep(0.05)
                    self.assertTrue(pid_file.exists(), "blocking compiler stub did not start")
                    compiler_pid = int(pid_file.read_text().strip())
                    proc.send_signal(signal.SIGTERM)
                    proc.wait(timeout=10)
                    self.assertNotEqual(proc.returncode, 0)
                    self.assertFalse(_pid_is_live(compiler_pid), "compiler stub survived SIGTERM")
                finally:
                    if proc.poll() is None:
                        proc.kill()
                        proc.wait(timeout=5)

    def test_parallel_e2e_runner_failure_and_cancellation(self):
        import contextlib
        import importlib.machinery
        import importlib.util
        import io
        import signal
        import time

        with tempfile.TemporaryDirectory() as temp_dir:
            temp = Path(temp_dir)
            # Exercise the real scripts/run-check parallel orchestrator (execute_check),
            # missing-step fail-closed guard, non-last E2E failure propagation, env scrubbing,
            # and non-finite float fallback.
            loader = importlib.machinery.SourceFileLoader("run_check", str(ROOT / "scripts/run-check"))
            spec = importlib.util.spec_from_loader(loader.name, loader)
            rc_mod = importlib.util.module_from_spec(spec)
            loader.exec_module(rc_mod)
            for bad_float in ("inf", "-inf", "nan", "-1"):
                os.environ["_ARTEL_CHECK_BAD_FLOAT"] = bad_float
                try:
                    self.assertEqual(rc_mod._finite_nonneg_float_env("_ARTEL_CHECK_BAD_FLOAT", 5.0), 5.0)
                finally:
                    os.environ.pop("_ARTEL_CHECK_BAD_FLOAT", None)

            prev_env = {k: os.environ.get(k) for k in rc_mod.SCRUB_ENV_VARS}
            try:
                for k in rc_mod.SCRUB_ENV_VARS:
                    os.environ[k] = "/poison"
                cleaned = rc_mod.build_clean_env()
                for k in rc_mod.SCRUB_ENV_VARS:
                    self.assertNotIn(k, cleaned)
            finally:
                for k, v in prev_env.items():
                    if v is None:
                        os.environ.pop(k, None)
                    else:
                        os.environ[k] = v

            # Missing expected step must fail closed (never silently skipped).
            err_buf = io.StringIO()
            with contextlib.redirect_stderr(err_buf):
                missing_rc = rc_mod.verify_and_flush_results(
                    ["lint", "test-e2e"],
                    {"lint": (0, 0.01, temp / "nonexistent.log")},
                )
            self.assertNotEqual(missing_rc, 0)
            self.assertIn("test-e2e (not executed)", err_buf.getvalue())

            # Real execute_check() DAG with stubbed commands: verify non-last E2E failure
            # propagates exit 7, and happy path executes every single planned step.
            real_plan = rc_mod.build_check_plan(ROOT, temp / "dummy-bc", "golangci-lint")
            e2e_names = [n for n, _ in real_plan["e2e"]]
            trace_dir = temp / "check-trace"
            trace_dir.mkdir(mode=0o700)

            def make_stub_plan(fail_step=None):
                def _builder(_root, _bc, _lint):
                    def cmd_for(name):
                        if name == fail_step:
                            return ["sh", "-c", f'touch "{trace_dir}/{name}"; echo "intentional fail {name}" >&2; exit 7']
                        return ["sh", "-c", f'touch "{trace_dir}/{name}"']
                    return {
                        "preflight": [(n, cmd_for(n)) for n, _ in real_plan["preflight"]],
                        "observer_build": (real_plan["observer_build"][0], cmd_for(real_plan["observer_build"][0])),
                        "bin_cache": (real_plan["bin_cache"][0], cmd_for(real_plan["bin_cache"][0])),
                        "fast": [(n, cmd_for(n)) for n, _ in real_plan["fast"]],
                        "observer_check": (real_plan["observer_check"][0], cmd_for(real_plan["observer_check"][0])),
                        "e2e": [(n, cmd_for(n)) for n in e2e_names],
                        "go_race": (real_plan["go_race"][0], cmd_for(real_plan["go_race"][0])),
                    }
                return _builder

            out_buf, err_buf = io.StringIO(), io.StringIO()
            with contextlib.redirect_stdout(out_buf), contextlib.redirect_stderr(err_buf):
                fail_rc = rc_mod.execute_check(
                    temp, dict(os.environ), e2e_jobs=4, plan_builder=make_stub_plan("test-notifications-e2e"),
                )
            self.assertEqual(fail_rc, 7, err_buf.getvalue())
            self.assertIn("intentional fail test-notifications-e2e", err_buf.getvalue())
            self.assertFalse((trace_dir / "test-race").exists(), "Phase 2 must not start after Phase 1 failure")

            for f in trace_dir.iterdir():
                f.unlink()
            out_buf, err_buf = io.StringIO(), io.StringIO()
            with contextlib.redirect_stdout(out_buf), contextlib.redirect_stderr(err_buf):
                ok_rc = rc_mod.execute_check(
                    temp, dict(os.environ), e2e_jobs=4, plan_builder=make_stub_plan(None),
                )
            self.assertEqual(ok_rc, 0, err_buf.getvalue())
            executed = {p.name for p in trace_dir.iterdir()}
            expected_all = {
                "preflight", "preflight-observer", "observer-build", "bin-cache",
                "lint", "build", "py_unit", "observer-check", "test-race", *e2e_names,
            }
            self.assertEqual(sorted(expected_all - executed), [])

            # Test the real scripts/e2e runner in an isolated copy with stubbed
            # node, with-test-binaries, preflight, and suite scripts (so base
            # toolchain and Node-less GitLab CI containers run this test cleanly).
            fake_root = temp / "repo"
            fake_bin = temp / "fake-bin"
            fake_bin.mkdir()
            fake_node = fake_bin / "node"
            fake_node.write_text("#!/bin/sh\nexit 0\n")
            fake_node.chmod(0o755)
            (fake_root / "scripts").mkdir(parents=True)
            (fake_root / "integrations/pi-observer/tests").mkdir(parents=True)
            (fake_root / "tests/e2e").mkdir(parents=True)

            e2e_copy = fake_root / "scripts/e2e"
            e2e_copy.write_text((ROOT / "scripts/e2e").read_text())
            e2e_copy.chmod(0o755)

            with_bin = fake_root / "scripts/with-test-binaries"
            with_bin.write_text(textwrap.dedent("""\
                #!/bin/sh
                set -eu
                if test "${1:-}" = "--build-only"; then
                    touch "$2/arteld"
                    exit 0
                fi
                ARTEL_TEST_BIN_DIR=$(mktemp -d "${TMPDIR:-/tmp}/artel-e2e-stub.XXXXXXXX")
                export ARTEL_TEST_BIN_DIR
                trap 'rm -rf -- "$ARTEL_TEST_BIN_DIR"' EXIT
                touch "$ARTEL_TEST_BIN_DIR/arteld"
                "$@"
            """))
            with_bin.chmod(0o755)
            (fake_root / "integrations/pi-observer/tests/preflight.mjs").write_text("process.exit(0);\n")
            (fake_root / "integrations/pi-observer/tests/result_pty.py").write_text("print('result_pty ok')\n")
            (fake_root / "integrations/pi-observer/tests/questions_pty.py").write_text("print('questions_pty ok')\n")
            (fake_root / "tests/e2e/observer_acceptance.py").write_text(textwrap.dedent("""\
                import os, signal, subprocess, sys, time
                from pathlib import Path
                if "--negative-probe" in sys.argv:
                    print("observer_negative ok")
                    sys.exit(0)
                if os.environ.get("STUB_E2E_IGNORE_TERM") == "1":
                    signal.signal(signal.SIGTERM, signal.SIG_IGN)
                bin_file = os.environ.get("STUB_E2E_BIN_DIR_FILE")
                if bin_file:
                    Path(bin_file).write_text(os.environ.get("ARTEL_TEST_BIN_DIR", ""))
                orphan_file = os.environ.get("STUB_E2E_ORPHAN_PID")
                if orphan_file:
                    child = subprocess.Popen(
                        ["sleep", "30"],
                        stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
                    )
                    Path(orphan_file).write_text(str(child.pid))
                    sys.exit(9)
                pid_file = os.environ.get("STUB_E2E_BLOCK_PID")
                if pid_file:
                    Path(pid_file).write_text(str(os.getpid()))
                    time.sleep(30)
                if os.environ.get("STUB_E2E_FAIL_OBSERVER") == "1":
                    print("observer_acceptance intentional fail", file=sys.stderr)
                    sys.exit(9)
                print("observer_acceptance ok")
            """))

            stub_tmp = temp / "e2e-tmp"
            stub_tmp.mkdir()
            env = dict(
                os.environ,
                PATH=f"{fake_bin}:/usr/bin:/bin",
                TMPDIR=str(stub_tmp),
                E2E_JOBS="4",
                ARTEL_E2E_KILL_GRACE_S="0.25",
            )
            env.pop("ARTEL_TEST_BIN_DIR", None)

            # Failure in a non-last suite must fail scripts/e2e cleanly and
            # terminate any surviving descendants in that suite's process group.
            orphan_pid_file = temp / "e2e-orphan.pid"
            res_fail = subprocess.run(
                [str(e2e_copy)],
                cwd=fake_root,
                env=dict(env, STUB_E2E_FAIL_OBSERVER="1", STUB_E2E_ORPHAN_PID=str(orphan_pid_file)),
                capture_output=True, text=True, timeout=15, check=False,
            )
            self.assertNotEqual(res_fail.returncode, 0)
            self.assertIn("observer_acceptance failed", res_fail.stderr)
            self.assertIn("questions_pty ok", res_fail.stdout)
            orphan_pid = int(orphan_pid_file.read_text().strip())
            self.assertFalse(_pid_is_live(orphan_pid), "surviving suite descendant outlived failed suite")

            # SIGTERM to scripts/e2e in parallel and sequential (E2E_JOBS=1,
            # TERM-resistant suite) modes must escalate, terminate child suites,
            # and remove supervisor-owned fixture binary directories.
            for mode_jobs, ignore_term in (("4", "0"), ("1", "1")):
                with self.subTest(e2e_jobs=mode_jobs, ignore_term=ignore_term):
                    pid_file = temp / f"e2e-child-{mode_jobs}.pid"
                    bin_file = temp / f"e2e-bindir-{mode_jobs}.txt"
                    with subprocess.Popen(
                        [str(e2e_copy)],
                        cwd=fake_root,
                        env=dict(env, E2E_JOBS=mode_jobs, STUB_E2E_BLOCK_PID=str(pid_file),
                                 STUB_E2E_BIN_DIR_FILE=str(bin_file), STUB_E2E_IGNORE_TERM=ignore_term),
                        stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True,
                    ) as proc:
                        try:
                            deadline = time.monotonic() + 10.0
                            while not pid_file.exists() and time.monotonic() < deadline:
                                time.sleep(0.05)
                            self.assertTrue(pid_file.exists(), "blocking e2e child did not start")
                            child_pid = int(pid_file.read_text().strip())
                            recorded_bin_dir = bin_file.read_text().strip()
                            self.assertTrue(recorded_bin_dir, "fixture binary dir was not recorded")
                            proc.send_signal(signal.SIGTERM)
                            proc.wait(timeout=15)
                            self.assertEqual(proc.returncode, 128 + signal.SIGTERM)
                            self.assertFalse(_pid_is_live(child_pid), "e2e child survived SIGTERM")
                            self.assertFalse(Path(recorded_bin_dir).exists(), "fixture binary dir leaked after SIGTERM")
                        finally:
                            if proc.poll() is None:
                                proc.kill()
                                proc.wait(timeout=5)

    def test_with_test_binaries_isolates_command_runs_from_inherited_env(self):
        with tempfile.TemporaryDirectory() as temp_dir:
            temp = Path(temp_dir)
            fake_bin = temp / "bin"
            fake_bin.mkdir()
            fake_go = fake_bin / "go"
            fake_go.write_text(textwrap.dedent("""\
                #!/usr/bin/env python3
                import sys
                from pathlib import Path
                args = sys.argv[1:]
                out_idx = args.index("-o")
                out = args[out_idx + 1]
                pkgs = [a for a in args[out_idx + 2:] if a.startswith("./")]
                if out.endswith("/"):
                    for pkg in pkgs:
                        Path(out, Path(pkg).name).write_text("stub")
                else:
                    Path(out).write_text("stub")
            """))
            fake_go.chmod(0o755)

            inherited = temp / "inherited"
            inherited.mkdir()
            sentinel = inherited / "arteld"
            sentinel.write_text("outer-sentinel")
            env = dict(os.environ, PATH=f"{fake_bin}:/usr/bin:/bin",
                       TMPDIR=str(temp), ARTEL_TEST_BIN_DIR=str(inherited))

            seen = []
            for _ in range(2):
                res = subprocess.run(
                    [str(ROOT / "scripts/with-test-binaries"), "sh", "-c", 'printf "%s" "$ARTEL_TEST_BIN_DIR"'],
                    cwd=ROOT, env=env, capture_output=True, text=True, timeout=10, check=False,
                )
                self.assertEqual(res.returncode, 0, res.stderr)
                seen.append(res.stdout)
                self.assertNotEqual(res.stdout, str(inherited))
                self.assertFalse(Path(res.stdout).exists(), "wrapper leaked temporary bin dir")
            self.assertNotEqual(seen[0], seen[1])
            self.assertEqual(sentinel.read_text(), "outer-sentinel")

            build_only = temp / "build-only"
            build_only.mkdir(mode=0o700)
            build_only.chmod(0o700)
            res_bo = subprocess.run(
                [str(ROOT / "scripts/with-test-binaries"), "--build-only", str(build_only)],
                cwd=ROOT, env=env, capture_output=True, text=True, timeout=10, check=False,
            )
            self.assertEqual(res_bo.returncode, 0, res_bo.stderr)
            self.assertTrue((build_only / "arteld").exists())
            self.assertTrue((build_only / "artelctl").exists())
            self.assertEqual(sentinel.read_text(), "outer-sentinel")

            # Existing non-0700 output dir must be refused without mutating its permissions.
            shared_out = temp / "shared-out"
            shared_out.mkdir(mode=0o755)
            shared_out.chmod(0o755)
            res_shared = subprocess.run(
                [str(ROOT / "scripts/with-test-binaries"), "--build-only", str(shared_out)],
                cwd=ROOT, env=env, capture_output=True, text=True, timeout=10, check=False,
            )
            self.assertNotEqual(res_shared.returncode, 0)
            self.assertEqual(shared_out.stat().st_mode & 0o777, 0o755)

            # Ambient ARTEL_TEST_BIN_CACHE must be ignored (only explicit --from-cache reuses binaries).
            stale_cache = temp / "stale-cache"
            stale_cache.mkdir(mode=0o700)
            stale_cache.chmod(0o700)
            for name in ("arteld", "artelctl", "arteltui", "artel", "tlsfixture"):
                p = stale_cache / name
                p.write_text("stale-poison")
                p.chmod(0o700)
            fresh_dir = temp / "fresh-dir"
            fresh_dir.mkdir(mode=0o700)
            fresh_dir.chmod(0o700)
            res_amb = subprocess.run(
                [str(ROOT / "scripts/with-test-binaries"), "--build-only", str(fresh_dir)],
                cwd=ROOT, env=dict(env, ARTEL_TEST_BIN_CACHE=str(stale_cache)),
                capture_output=True, text=True, timeout=10, check=False,
            )
            self.assertEqual(res_amb.returncode, 0, res_amb.stderr)
            self.assertEqual((fresh_dir / "arteld").read_text(), "stub")

            # Explicit --from-cache hardlinks verified 0700 cache binaries without invoking go build.
            cached_out = temp / "from-cache-dir"
            cached_out.mkdir(mode=0o700)
            cached_out.chmod(0o700)
            res_fc = subprocess.run(
                [str(ROOT / "scripts/with-test-binaries"), "--from-cache", str(stale_cache), "--build-only", str(cached_out)],
                cwd=ROOT, env=dict(os.environ, PATH="/usr/bin:/bin", TMPDIR=str(temp)),
                capture_output=True, text=True, timeout=10, check=False,
            )
            self.assertEqual(res_fc.returncode, 0, res_fc.stderr)
            self.assertEqual((cached_out / "arteld").read_text(), "stale-poison")

            # Explicit --from-cache refuses pre-existing destination files without modifying source cache.
            res_dup = subprocess.run(
                [str(ROOT / "scripts/with-test-binaries"), "--from-cache", str(stale_cache), "--build-only", str(cached_out)],
                cwd=ROOT, env=dict(os.environ, PATH="/usr/bin:/bin", TMPDIR=str(temp)),
                capture_output=True, text=True, timeout=10, check=False,
            )
            self.assertNotEqual(res_dup.returncode, 0)

            # Symlink output dir with trailing slash must still be refused fail-closed.
            sym_target = temp / "sym-real-target"
            sym_target.mkdir(mode=0o700)
            sym_target.chmod(0o700)
            sym_out = temp / "sym-out-link"
            sym_out.symlink_to(sym_target)
            res_sym = subprocess.run(
                [str(ROOT / "scripts/with-test-binaries"), "--from-cache", str(stale_cache), "--build-only", f"{sym_out}/"],
                cwd=ROOT, env=dict(os.environ, PATH="/usr/bin:/bin", TMPDIR=str(temp)),
                capture_output=True, text=True, timeout=10, check=False,
            )
            self.assertNotEqual(res_sym.returncode, 0)
            self.assertEqual(list(sym_target.iterdir()), [])

            # Non-0700 cache directory must fail closed without creating or modifying output dir.
            bad_cache = temp / "bad-cache"
            bad_cache.mkdir(mode=0o755)
            bad_cache.chmod(0o755)
            for name in ("arteld", "artelctl", "arteltui", "artel", "tlsfixture"):
                p = bad_cache / name
                p.write_text("bad")
                p.chmod(0o700)
            bad_out = temp / "bad-out"
            res_bad_cache = subprocess.run(
                [str(ROOT / "scripts/with-test-binaries"), "--from-cache", str(bad_cache), "--build-only", str(bad_out)],
                cwd=ROOT, env=dict(os.environ, PATH="/usr/bin:/bin", TMPDIR=str(temp)),
                capture_output=True, text=True, timeout=10, check=False,
            )
            self.assertNotEqual(res_bad_cache.returncode, 0)
            self.assertFalse(bad_out.exists(), "failed --from-cache validation must not create output dir")

            # Unknown acceptance --group / --phase names must fail closed with exit 2.
            fake_bin_dir = temp / "dummy-e2e-bin"
            fake_bin_dir.mkdir(mode=0o700)
            fake_bin_dir.chmod(0o700)
            for script_rel, bad_args in (
                ("tests/e2e/acp_acceptance.py", ["--group", "setup_recovery_typo"]),
                ("tests/e2e/tui_acceptance.py", ["--group", "nonexistent"]),
                ("tests/e2e/observer_acceptance.py", ["--phase", "nonexistent"]),
            ):
                res_bad_grp = subprocess.run(
                    ["python3", "-B", str(ROOT / script_rel), *bad_args],
                    cwd=ROOT, env=dict(os.environ, ARTEL_TEST_BIN_DIR=str(fake_bin_dir)),
                    capture_output=True, text=True, timeout=10, check=False,
                )
                self.assertEqual(res_bad_grp.returncode, 2, (script_rel, res_bad_grp.stdout, res_bad_grp.stderr))

            # Parallel E2E group runner must terminate descendants and remove both binary and
            # working directories (genuinely created under TMPDIR) on both timeout AND SIGTERM.
            stub_group_script = temp / "stub_group_suite.py"
            child_pid_file = temp / "group-descendant.pid"
            seen_workdirs = temp / "seen-workdirs.txt"
            stub_group_script.write_text(textwrap.dedent(f"""\
                import argparse, os, subprocess, sys, time
                from pathlib import Path
                p = argparse.ArgumentParser()
                p.add_argument("--group", required=True)
                p.add_argument("--workdir", required=True)
                args = p.parse_args()
                with open({str(seen_workdirs)!r}, "a") as fh:
                    fh.write(args.workdir + "\\n")
                if args.group == "hang":
                    c = subprocess.Popen(["sleep", "30"])
                    Path({str(child_pid_file)!r}).write_text(str(c.pid))
                    time.sleep(30)
                time.sleep(30)
            """))

            # 1) Deterministic timeout masking check in a fresh interpreter with TMPDIR=pg_tmp:
            #    earlier-listed 'sibling' has a 30s deadline while later-listed 'hang' times out
            #    at 0.5s, proving canceled 'sibling' cannot mask initiating timeout exit 124.
            pg_tmp = temp / "pg-tmp"
            pg_tmp.mkdir(mode=0o700)
            pg_tmp.chmod(0o700)
            pg_runner_code = (
                f"import sys; from pathlib import Path; sys.path.insert(0, {str(ROOT / 'tests/e2e')!r}); "
                f"import parallel_groups; parallel_groups.run_parallel_groups("
                f"{str(stub_group_script)!r}, Path({str(stale_cache)!r}), ('sibling', 'hang'), "
                f"timeout_s=30.0, timeout_by_group={{'sibling': 30.0, 'hang': 0.5}}, "
                f"label='stub', prefix='artel-pg')"
            )
            res_pg_to = subprocess.run(
                ["python3", "-B", "-c", pg_runner_code],
                cwd=ROOT, env=dict(os.environ, TMPDIR=str(pg_tmp)),
                capture_output=True, text=True, timeout=15, check=False,
            )
            self.assertEqual(res_pg_to.returncode, 124, res_pg_to.stdout + res_pg_to.stderr)
            self.assertIn("--- FAIL stub --group hang (rc=124) ---", res_pg_to.stderr)
            self.assertIn("--- CANCELED stub --group sibling", res_pg_to.stderr)
            recorded_wds = [Path(ln) for ln in seen_workdirs.read_text().splitlines() if ln.strip()]
            self.assertTrue(recorded_wds and all(wd.parent == pg_tmp for wd in recorded_wds), recorded_wds)
            self.assertTrue(child_pid_file.exists())
            self.assertFalse(_pid_is_live(int(child_pid_file.read_text().strip())), "group descendant outlived timeout")
            self.assertEqual(list(pg_tmp.iterdir()), [], "parallel_groups leaked temp directories after timeout")

            # 2) External SIGTERM path in a fresh interpreter with TMPDIR=pg_term_tmp.
            import signal
            import time
            pg_term_tmp = temp / "pg-term-tmp"
            pg_term_tmp.mkdir(mode=0o700)
            pg_term_tmp.chmod(0o700)
            child_pid_file.unlink()
            seen_workdirs.unlink()
            pg_term_code = (
                f"import sys; from pathlib import Path; sys.path.insert(0, {str(ROOT / 'tests/e2e')!r}); "
                f"import parallel_groups; parallel_groups.run_parallel_groups("
                f"{str(stub_group_script)!r}, Path({str(stale_cache)!r}), ('sibling', 'hang'), "
                f"timeout_s=30.0, label='stub', prefix='artel-pg-term')"
            )
            with subprocess.Popen(
                ["python3", "-B", "-c", pg_term_code],
                cwd=ROOT, env=dict(os.environ, TMPDIR=str(pg_term_tmp)),
                stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True,
            ) as pg_proc:
                try:
                    deadline = time.monotonic() + 10.0
                    while not child_pid_file.exists() and time.monotonic() < deadline:
                        time.sleep(0.05)
                    self.assertTrue(child_pid_file.exists(), "group descendant did not start")
                    desc_pid = int(child_pid_file.read_text().strip())
                    pg_proc.send_signal(signal.SIGTERM)
                    pg_proc.wait(timeout=10)
                    self.assertEqual(pg_proc.returncode, 128 + signal.SIGTERM)
                    self.assertFalse(_pid_is_live(desc_pid), "group descendant survived SIGTERM")
                finally:
                    if pg_proc.poll() is None:
                        pg_proc.kill()
                        pg_proc.wait(timeout=5)
            term_wds = [Path(ln) for ln in seen_workdirs.read_text().splitlines() if ln.strip()]
            self.assertTrue(term_wds and all(wd.parent == pg_term_tmp for wd in term_wds), term_wds)
            self.assertEqual(list(pg_term_tmp.iterdir()), [], "parallel_groups leaked temp directories after SIGTERM")

    def test_go_ci_runs_full_package_suite_in_both_modes_without_vm(self):
        workflow = (ROOT / ".github/workflows/ci.yml").read_text()
        self.assertNotIn("research-vm", workflow)
        self.assertNotIn("qemu-system", workflow)
        self.assertNotIn("comm -23", workflow)
        self.assertFalse((ROOT / "scripts/research-vm").exists())
        self.assertFalse((ROOT / "scripts/research-vm-guest").exists())
        self.assertFalse((ROOT / ".github/ci/research-vm.Dockerfile").exists())
        self.assertFalse((ROOT / ".github/ci/research-vm-guest").exists())

        blocks = re.findall(r"(?m)^        run: \|\n((?:^          .*\n|^\n)+)", workflow)
        self.assertEqual(len(blocks), 1, workflow)
        script = textwrap.dedent(blocks[0])

        expected_packages = [
            "github.com/lllypuk/artel/cmd/artelctl",
            "github.com/lllypuk/artel/cmd/arteld",
            "github.com/lllypuk/artel/internal/acp",
            "github.com/lllypuk/artel/internal/app",
            "github.com/lllypuk/artel/internal/domain",
        ]
        stubs = """
            golangci-lint() { echo "golangci-lint v2.16.0"; }
            gofmt() { :; }
            go() {
                if [[ "$1" == version ]]; then echo "go1.27.5"; return 0; fi
                if [[ "$1" == list && "$2" == "./..." ]]; then
                    printf '%s\\n' \
                        github.com/lllypuk/artel/cmd/artelctl \
                        github.com/lllypuk/artel/cmd/arteld \
                        github.com/lllypuk/artel/internal/acp \
                        github.com/lllypuk/artel/internal/app \
                        github.com/lllypuk/artel/internal/domain
                    return 0
                fi
                if [[ "$1" == test ]]; then
                    echo "$*" >> "$TRACE"
                    if [[ " $* " == *" -race "* ]]; then return "$RACE_STATUS"; fi
                    return "$NORMAL_STATUS"
                fi
                if [[ "$1" == build ]]; then
                    echo "$*" >> "$TRACE"
                    return 0
                fi
                return 2
            }
        """
        for normal, race in (("0", "0"), ("42", "0"), ("0", "43")):
            with self.subTest(normal=normal, race=race):
                result, trace = run_ci_shell(script, stubs, NORMAL_STATUS=normal, RACE_STATUS=race)
                success = normal == race == "0"
                self.assertEqual(result.returncode == 0, success, result.stderr)
                test_lines = [line for line in trace if line.startswith("test ")]
                if normal != "0":
                    self.assertEqual(len(test_lines), 1, trace)
                else:
                    self.assertEqual(len(test_lines), 2, trace)
                    for invocation, is_race in zip(test_lines, (False, True)):
                        args = invocation.split()
                        self.assertEqual("-race" in args, is_race)
                        self.assertIn("-count=1", args)
                        if is_race:
                            self.assertIn("-timeout=20m", args)
                        pkg_args = [arg for arg in args[1:] if not arg.startswith("-")]
                        self.assertEqual(pkg_args, expected_packages)
                        self.assertFalse(any(arg.startswith(("-run", "-skip")) for arg in args))
                if success:
                    self.assertIn("build ./cmd/...", trace)

    def test_pre_mr_verifies_modules_runs_check_and_rejects_checkout_drift(self):
        with tempfile.TemporaryDirectory() as directory:
            temp = Path(directory)
            checkout = temp / "checkout"
            scripts = checkout / "scripts"
            scripts.mkdir(parents=True)
            (scripts / "pre-mr").write_text((ROOT / "scripts/pre-mr").read_text())
            trace = temp / "trace"
            bash_env = temp / "stubs"
            bash_env.write_text("""
                go() { [[ "$*" == "mod verify" ]] && echo verify >> "$TRACE"; }
                make() {
                    [[ "$*" == check ]] || return 2
                    echo check >> "$TRACE"
                    if [[ "$DRIFT" == untracked ]]; then touch untracked; fi
                    if [[ "$DRIFT" == head ]]; then
                        git -c user.name=Tester -c user.email=tester@localhost \
                            commit --allow-empty -qm 'change HEAD'
                    fi
                }
            """)
            env = dict(PATH="/usr/bin:/bin", HOME=directory, GIT_CONFIG_NOSYSTEM="1",
                       BASH_ENV=str(bash_env), TRACE=str(trace))

            def git(*args):
                return subprocess.check_output(
                    ["git", "-c", "user.name=Tester", "-c", "user.email=tester@localhost",
                     "-C", checkout, *args], env=env, text=True,
                ).strip()

            def commit():
                git("add", "-A")
                git("commit", "-qm", "test fixture")
                return git("rev-parse", "HEAD")

            def check(base, expected, drift="", status=0):
                trace.write_text("")
                result = subprocess.run(
                    ["bash", scripts / "pre-mr", base], cwd=checkout, text=True,
                    capture_output=True, timeout=10, env=dict(env, DRIFT=drift),
                )
                self.assertEqual(result.returncode, status, result.stdout + result.stderr)
                self.assertEqual(trace.read_text().splitlines(), expected)

            git("init", "-q")
            readme = checkout / "README.md"
            readme.write_text("before")
            base = commit()
            readme.write_text("after")
            docs = commit()
            check(base, ["verify", "check"])
            check("missing-main", ["verify", "check"])
            check("--vm-only", [], status=2)
            check(docs, ["verify", "check"], drift="untracked", status=1)
            (checkout / "untracked").unlink()
            check(docs, ["verify", "check"], drift="head", status=1)


if __name__ == "__main__":
    unittest.main()
