"""Checks for building the daemon, CLI and optional Pi extension."""
import os
from pathlib import Path
import re
import subprocess
import unittest

ROOT = Path(__file__).resolve().parent.parent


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

    def test_go_ci_runs_both_test_modes_on_host_and_guest(self):
        workflow = (ROOT / ".github/workflows/ci.yml").read_text()
        guest = (ROOT / ".github/ci/research-vm-guest").read_text()
        host_commands = {line.strip() for line in workflow.splitlines()}
        guest_commands = {line.strip().partition(" || ")[0] for line in guest.splitlines()}
        self.assertIn("go build ./cmd/...", host_commands)
        for mode in ("", " -race"):
            self.assertIn(f'go test{mode} -count=1 "${{packages[@]}}"', host_commands)
            self.assertIn(f"ci_go test{mode} -count=1 -timeout=20m ./internal/acp ./internal/app", guest_commands)


if __name__ == "__main__":
    unittest.main()
