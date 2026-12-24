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
        required = {"lint", "test", "test-race", "build", "observer-check", "test-e2e", "test-acp-e2e", "test-stats-e2e", "test-notifications-e2e", "test-tui-e2e"}
        self.assertEqual(sorted(required - scheduled), [], result.stdout)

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
