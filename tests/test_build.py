"""Checks for building the daemon, CLI and optional Pi extension."""
import json
import os
from pathlib import Path
import subprocess
import unittest

ROOT = Path(__file__).resolve().parent.parent


class BuildTests(unittest.TestCase):
    def test_preflight_failure_exit_codes(self):
        env = dict(os.environ, GOLANGCI_LINT="/nonexistent-artel-lint")
        result = subprocess.run([str(ROOT / "scripts/preflight")], cwd=ROOT, env=env,
                                capture_output=True, text=True, check=False)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("golangci-lint 2.16.0 required", result.stdout + result.stderr)

    def test_observer_artifact_is_explicit_and_standalone(self):
        manifest = json.loads((ROOT / 'integrations/pi-observer/package.json').read_text())
        self.assertEqual(manifest['pi']['extensions'], ['./dist/index.mjs'])
        self.assertNotIn('dependencies', manifest)
        self.assertIn('$(MAKE) observer-check', (ROOT / 'Makefile').read_text())

    def test_go_ci_and_local_e2e_checks(self):
        workflow = (ROOT / '.github/workflows/ci.yml').read_text()
        self.assertIn('  go:\n', workflow)
        self.assertIn('go test ./...', workflow)
        self.assertIn('go test -race ./...', workflow)
        self.assertIn('go build ./cmd/...', workflow)
        self.assertIn('$(MAKE) test-e2e', (ROOT / 'Makefile').read_text())


if __name__ == "__main__":
    unittest.main()
