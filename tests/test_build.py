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
            ["make", "--dry-run", "--trace", "--no-print-directory", "check"],
            cwd=ROOT, env=dict(os.environ, LC_ALL="C"), capture_output=True, text=True, timeout=10,
        )
        self.assertEqual(result.returncode, 0, result.stderr)
        # GNU Make 4.3 can print "target ... does not exist" for phony targets.
        scheduled = set(re.findall(r"(?m)^[^:\n]+:\d+: (?:update )?target '([^'\n]+)'", result.stdout))
        required = {
            "lint", "test", "test-race", "build", "observer-check",
            "test-e2e", "test-acp-e2e", "test-stats-e2e", "test-notifications-e2e",
            "test-callbacks-e2e", "test-block-reactions-e2e", "test-tui-e2e",
        }
        self.assertEqual(sorted(required - scheduled), [], result.stdout)

    def test_run_go_tests_partition_verification_and_runner_contracts(self):
        import importlib.machinery
        import importlib.util

        loader = importlib.machinery.SourceFileLoader("run_go_tests", str(ROOT / "scripts/run-go-tests"))
        spec = importlib.util.spec_from_loader(loader.name, loader)
        mod = importlib.util.module_from_spec(spec)
        loader.exec_module(mod)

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
                pat = sys.argv[sys.argv.index("-test.run") + 1]
                rx = re.compile(pat)
                matched = [t for t in tests if rx.match(t)]
                mode = os.environ.get("STUB_MODE", "")
                if mode == "hang":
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
                    tests = [f"TestStub{{i}}" for i in range(12)]
                    stub = {stub_template!r}.replace("__TESTS__", repr(tests))
                    out_path.write_text(stub)
                    out_path.chmod(out_path.stat().st_mode | stat.S_IXUSR)
                    sys.exit(0)
                sys.exit(2)
            """))
            fake_go.chmod(0o755)
            base_env = dict(os.environ, PATH=f"{fake_bin}:/usr/bin:/bin")
            base_env.pop("ARTEL_TEST_WORKERS", None)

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
            self.assertFalse(any(line.startswith("build ") for line in trace_lines), trace_lines)

            # Single-worker fallback enforces sequential `-p=1 -parallel=1`, creates
            # a runner-owned fixture cache, and lets `go test` manage per-package
            # timeouts instead of applying one shard watchdog across the serial run.
            trace.write_text("")
            res_seq = subprocess.run(
                ["python3", "-B", str(ROOT / "scripts/run-go-tests"), "--timeout", "100ms", "./..."],
                cwd=ROOT, env=dict(base_env, ARTEL_TEST_WORKERS="1", STUB_SERIAL_SLEEP="2.3"),
                capture_output=True, text=True, timeout=15, check=False,
            )
            self.assertEqual(res_seq.returncode, 0, res_seq.stdout + res_seq.stderr)
            seq_lines = trace.read_text().splitlines()
            self.assertEqual(len(seq_lines), 1, seq_lines)
            self.assertIn("-p=1", seq_lines[0])
            self.assertIn("-parallel=1", seq_lines[0])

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
                ["python3", "-B", str(ROOT / "scripts/run-go-tests"), "--workers", "2", "--timeout", "1s", "./..."],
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
        import signal
        import time

        with tempfile.TemporaryDirectory() as temp_dir:
            temp = Path(temp_dir)
            # Reuse the real check recipe structure with stubbed E2E targets so
            # we prove a single failing parallel E2E target fails `make check`.
            makefile = (ROOT / "Makefile").read_text()
            e2e_line = next(
                line for line in makefile.splitlines()
                if "test-e2e" in line and "test-tui-e2e" in line and "-j$(E2E_JOBS)" in line
            )
            stub_mk = temp / "Makefile"
            stub_mk.write_text(textwrap.dedent("""\
                .PHONY: check test-e2e test-acp-e2e test-stats-e2e test-notifications-e2e test-callbacks-e2e test-block-reactions-e2e test-tui-e2e
                E2E_JOBS ?= 4
                test-e2e test-acp-e2e test-stats-e2e test-callbacks-e2e test-block-reactions-e2e test-tui-e2e:
                \t@sleep 0.05
                test-notifications-e2e:
                \t@echo "intentional parallel e2e failure" >&2; exit 7
                check:
            """) + e2e_line + "\n")
            res = subprocess.run(
                ["make", "-f", str(stub_mk), "check"],
                cwd=temp, capture_output=True, text=True, timeout=15, check=False,
            )
            self.assertNotEqual(res.returncode, 0)
            self.assertIn("intentional parallel e2e failure", res.stderr)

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
            env = dict(os.environ, PATH=f"{fake_bin}:/usr/bin:/bin", TMPDIR=str(stub_tmp), E2E_JOBS="4")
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
                out = args[args.index("-o") + 1]
                if out.endswith("/"):
                    Path(out, "artelctl").write_text("stub")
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
            build_only.mkdir()
            res_bo = subprocess.run(
                [str(ROOT / "scripts/with-test-binaries"), "--build-only", str(build_only)],
                cwd=ROOT, env=env, capture_output=True, text=True, timeout=10, check=False,
            )
            self.assertEqual(res_bo.returncode, 0, res_bo.stderr)
            self.assertTrue((build_only / "arteld").exists())
            self.assertTrue((build_only / "artelctl").exists())
            self.assertEqual(sentinel.read_text(), "outer-sentinel")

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
