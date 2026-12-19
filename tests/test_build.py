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
                     TRACE=str(trace), **variables),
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

    def test_go_ci_runs_both_test_modes_on_host(self):
        workflow = (ROOT / ".github/workflows/ci.yml").read_text()
        host_commands = {line.strip() for line in workflow.splitlines()}
        self.assertIn("go build ./cmd/...", host_commands)
        self.assertIn('go test -count=1 "${packages[@]}"', host_commands)
        self.assertIn('go test -race -count=1 -timeout=20m "${packages[@]}"', host_commands)

    def test_ci_requires_both_research_vm_boots(self):
        workflow = (ROOT / ".github/workflows/ci.yml").read_text()
        blocks = re.findall(r"(?m)^        run: \|\n((?:^          .*\n|^\n)+)", workflow)
        launcher, = [textwrap.dedent(block) for block in blocks if "qemu-system-x86_64" in block]
        stubs = """
            getent() { return 2; }
            docker() {
                local mode
                case "$*" in
                    *artel_ci=supported*) mode=supported ;;
                    *artel_ci=unavailable*) mode=unavailable ;;
                    *) return 2 ;;
                esac
                echo "$mode" >> "$TRACE"
                if [[ "$mode" == "$FAILED_BOOT" ]]; then return 42; fi
                echo "ARTEL_CI_PASS $mode"
                return 33
            }
        """
        for failure, boots in (("", ["supported", "unavailable"]),
                               ("supported", ["supported"]),
                               ("unavailable", ["supported", "unavailable"])):
            with self.subTest(failed_boot=failure):
                result, trace = run_ci_shell(launcher, stubs, FAILED_BOOT=failure)
                self.assertEqual(trace, boots, result.stderr)
                self.assertEqual(result.returncode == 0, not failure, result.stderr)

    def test_supported_guest_requires_both_full_test_runs(self):
        guest = (ROOT / ".github/ci/research-vm-guest").read_text()
        stubs = """
            mount() { :; }
            mkdir() { :; }
            ip() { :; }
            cd() { :; }
            sed() { echo supported; }
            python3() { cat >/dev/null; }
            setpriv() {
                while [[ "$1" != go && "$1" != sh ]]; do shift; done
                if [[ "$1" == sh ]]; then return 0; fi
                shift
                if [[ "$1" != test ]]; then return 0; fi
                echo "$*" >> "$TRACE"
                if [[ " $* " == *" -race "* ]]; then return "$RACE_STATUS"; fi
                return "$NORMAL_STATUS"
            }
        """
        for normal, race in (("0", "0"), ("42", "0"), ("0", "43")):
            with self.subTest(normal=normal, race=race):
                result, trace = run_ci_shell(guest, stubs, NORMAL_STATUS=normal, RACE_STATUS=race)
                self.assertEqual(len(trace), 2, result.stderr)
                for invocation, is_race in zip(trace, (False, True)):
                    args = invocation.split()
                    self.assertEqual("-race" in args, is_race)
                    self.assertEqual(args[-2:], ["./internal/acp", "./internal/app"])
                    self.assertFalse(any(arg.startswith(("-run", "-skip")) for arg in args))
                success = normal == race == "0"
                self.assertEqual(result.returncode == 0, success, result.stderr)
                self.assertEqual("ARTEL_CI_PASS supported" in result.stdout, success)


if __name__ == "__main__":
    unittest.main()
