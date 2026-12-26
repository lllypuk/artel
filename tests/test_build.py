"""Checks for building the daemon, CLI and optional Pi extension."""
import os
from pathlib import Path
import re
import subprocess
import tempfile
import textwrap
import unittest

ROOT = Path(__file__).resolve().parent.parent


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

        # Execution verification must require every planned Test*/Fuzz* to report a
        # top-level terminal result and fail closed on empty matches or silent skips.
        ok_out = (
            "=== RUN   TestA\n--- PASS: TestA (0.01s)\n"
            "=== RUN   TestSkip\n--- SKIP: TestSkip (0.00s)\n"
            "=== RUN   FuzzWire\n--- PASS: FuzzWire (0.01s)\nPASS\n"
        )
        rc, _, completed = mod.verify_shard_execution(["TestA", "TestSkip", "FuzzWire", "ExampleDocOnly"], 0, ok_out)
        self.assertEqual(rc, 0)
        self.assertEqual(completed, {"TestA", "TestSkip", "FuzzWire"})

        rc_missing, out_missing, _ = mod.verify_shard_execution(["TestA", "TestMissing"], 0, ok_out)
        self.assertEqual(rc_missing, 1)
        self.assertIn("TestMissing", out_missing)

        rc_warn, out_warn, _ = mod.verify_shard_execution(
            ["TestA"], 0, "testing: warning: no tests to run\nPASS\n",
        )
        self.assertEqual(rc_warn, 1)
        self.assertIn("matched zero tests", out_warn)

        # End-to-end smoke of scripts/run-go-tests with a stubbed `go` binary verifying:
        # -race propagation to `go list`, `go build`, and `go test -c`, sharded execution,
        # and fail-closed exit when any shard fails or omits a planned test.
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
                import os, re, sys
                tests = __TESTS__
                if "-test.list" in sys.argv:
                    for t in tests:
                        print(t)
                    sys.exit(0)
                pat = sys.argv[sys.argv.index("-test.run") + 1]
                rx = re.compile(pat)
                matched = [t for t in tests if rx.match(t)]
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
                print("PASS")
            """)
            fake_go.write_text(textwrap.dedent(f"""\
                #!/usr/bin/env python3
                import stat, sys
                from pathlib import Path
                trace = Path({str(trace)!r})
                with trace.open("a") as fh:
                    fh.write(" ".join(sys.argv[1:]) + "\\n")
                args = sys.argv[1:]
                if args and args[0] == "list":
                    print("github.com/lllypuk/artel/internal/store\\t{pkg_store}\\t1\\t0")
                    print("github.com/lllypuk/artel/internal/jsonwire\\t{pkg_notest}\\t0\\t0")
                    sys.exit(0)
                if args and args[0] == "build":
                    sys.exit(0)
                if args and args[0] == "test" and "-c" in args:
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

            res_ok = subprocess.run(
                ["python3", "-B", str(ROOT / "scripts/run-go-tests"), "--race", "--workers", "2", "./..."],
                cwd=ROOT, env=base_env, capture_output=True, text=True, timeout=15, check=False,
            )
            self.assertEqual(res_ok.returncode, 0, res_ok.stdout + res_ok.stderr)
            self.assertIn("2 shards, 12 tests", res_ok.stdout)
            trace_lines = trace.read_text().splitlines()
            self.assertTrue(any(line.startswith("list -race ") for line in trace_lines), trace_lines)
            self.assertTrue(any(line.startswith("build -race ") for line in trace_lines), trace_lines)
            self.assertTrue(any(line.startswith("test -race -c ") for line in trace_lines), trace_lines)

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

    def test_parallel_e2e_failure_fails_make_check(self):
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
