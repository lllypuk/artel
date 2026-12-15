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

    def test_go_ci_lists_test_race_and_build_commands(self):
        workflow = (ROOT / ".github/workflows/ci.yml").read_text()
        commands = set()
        block_indent = None
        for line in workflow.splitlines():
            content = line.partition("#")[0].rstrip()
            if not content:
                continue
            indent = len(content) - len(content.lstrip())
            if block_indent is not None and indent > block_indent:
                commands.add(tuple(content.split()))
                continue
            block_indent = None
            run = re.match(r"^ *(?:- +)?(run): *(.*)$", content)
            if run:
                command = run.group(2)
                if command in {"|", "|-", "|+"}:
                    block_indent = run.start(1)
                else:
                    commands.add(tuple(command.strip("\"'").split()))
        for command in ("go test ./...", "go test -race ./...", "go build ./cmd/..."):
            self.assertIn(tuple(command.split()), commands, command)


if __name__ == "__main__":
    unittest.main()
