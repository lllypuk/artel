"""Run the documented CLI commands only against a private temporary daemon."""
import json
import os
from pathlib import Path
import re
import selectors
import shlex
import subprocess
import tempfile
from string import Template
import unittest

ROOT = Path(__file__).resolve().parent.parent
INSTRUCTIONS = ("AGENTS.md", ".github/copilot-instructions.md", "README.md", "docs/development.md")
DOC_PATH = re.compile(r"(?<![\w./])(?:\./)?docs/[\w./-]+\.md\b")
PLAN_RUNNER_ARGS = re.compile(
    r"(?:^[ \t]*(?:(?:[-+*]|\d+[.)])[ \t]+)?|`)[ \t]*"
    r"(?:\$[ \t]+)?(?:env[ \t]+)?(?:[A-Za-z_]\w*=[^\s`]*[ \t]+)*"
    r"ralphex[ \t]+([^`\n;&|#]+)",
    re.MULTILINE,
)


class DocumentationTests(unittest.TestCase):
    @staticmethod
    def _github_anchors(path: Path):
        anchors = set()
        counts = {}
        in_code = False
        for line in path.read_text().splitlines():
            if line.strip().startswith("```"):
                in_code = not in_code
                continue
            if in_code:
                continue
            match = re.match(r"^#{1,6}\s+(.*)$", line)
            if not match:
                continue
            heading = match.group(1).strip()
            heading = re.sub(r"`", "", heading)
            heading = re.sub(r"\[([^\]]+)\]\([^)]+\)", r"\1", heading)
            slug = heading.lower()
            slug = re.sub(r"[^\w\s-]", "", slug, flags=re.UNICODE)
            slug = re.sub(r"\s", "-", slug)
            if slug in counts:
                counts[slug] += 1
                anchors.add(f"{slug}-{counts[slug]}")
            else:
                counts[slug] = 0
                anchors.add(slug)
        return anchors

    def test_active_document_links_resolve(self):
        for name in (
            *INSTRUCTIONS,
            "CHANGELOG.md",
            "PRODUCT.md",
            "docs/README.md",
            "docs/roadmap.md",
            "docs/tui.md",
            "docs/metrics.md",
            "docs/plans/README.md",
            "docs/plans/completed/README.md",
            "docs/architecture/README.md",
            "docs/architecture/target.md",
            "docs/architecture/20261215-callback-client-adapters.md",
            "docs/architecture/20261215-initiator-callback-receiver.md",
            "docs/architecture/delivery-boundaries.md",
            "docs/architecture/delivery-groups.md",
            "docs/architecture/epic-research.md",
            "docs/architecture/project-onboarding.md",
            "docs/architecture/task-merge-train.md",
            "docs/webui/README.md",
            "docs/experiments/acp-first-request/README.md",
            "docs/experiments/agent-efficiency/README.md",
            "docs/experiments/agent-efficiency/check-order/README.md",
            "docs/experiments/agent-efficiency/token-utility/README.md",
            "integrations/pi-observer/README.md",
            "tests/e2e/README.md",
            "skills/artel/SKILL.md",
        ):
            doc_path = ROOT / name
            text = doc_path.read_text()
            for target in re.findall(r"\]\(([^)]+)\)", text):
                if "://" not in target:
                    with self.subTest(document=name, target=target):
                        file_part, _, anchor = target.partition("#")
                        resolved = (doc_path.parent / file_part) if file_part else doc_path
                        self.assertTrue(resolved.exists())
                        if anchor and resolved.is_file() and resolved.suffix == ".md":
                            self.assertIn(anchor, self._github_anchors(resolved))

    def test_instruction_document_paths_resolve(self):
        for name in INSTRUCTIONS:
            for target in set(DOC_PATH.findall((ROOT / name).read_text())):
                with self.subTest(document=name, target=target):
                    self.assertTrue((ROOT / target).is_file())

    def test_plan_runner_examples_use_active_plans(self):
        archive = (ROOT / "docs/plans/completed").resolve()
        for name in INSTRUCTIONS:
            text = (ROOT / name).read_text()
            for arguments in PLAN_RUNNER_ARGS.findall(text):
                for target in DOC_PATH.findall(arguments):
                    with self.subTest(document=name, target=target):
                        self.assertFalse((ROOT / target).resolve().is_relative_to(archive))

    def test_v3_archive_inbound_links_to_active_docs_resolve(self):
        active_targets = {
            (ROOT / path).resolve()
            for path in (
                "docs/roadmap.md",
                "docs/plans/README.md",
                "docs/plans/completed/README.md",
                "docs/metrics.md",
                "docs/architecture/README.md",
                "docs/tui.md",
            )
        }
        checked = 0
        for name in (
            "docs/experiments/agent-efficiency/20261223/README.md",
            "docs/plans/completed/20261220-epic-research-queue.md",
            "docs/plans/completed/20261224-request-first.md",
            "docs/plans/completed/20261224-review-flow.md",
            "docs/plans/completed/20261225-check-order.md",
            "docs/plans/completed/20261225-flow-metrics.md",
            "docs/plans/completed/20261225-no-handoff-recovery.md",
            "docs/plans/completed/20261226-token-utility-pilot.md",
        ):
            doc_path = ROOT / name
            for target in re.findall(r"\]\(([^)]+)\)", doc_path.read_text()):
                if "://" in target:
                    continue
                file_part, _, anchor = target.partition("#")
                if not file_part:
                    continue
                resolved = (doc_path.parent / file_part).resolve()
                if resolved not in active_targets:
                    continue
                checked += 1
                with self.subTest(document=name, target=target):
                    self.assertTrue(resolved.is_file())
                    if anchor:
                        self.assertIn(anchor, self._github_anchors(resolved))
        self.assertGreater(checked, 0)

    def test_operator_skill_stays_within_available_cli_contract(self):
        skill_path = ROOT / "skills/artel/SKILL.md"
        text = skill_path.read_text()
        self.assertIn("artelctl init", text)
        self.assertIn("v0.1.0", text)
        self.assertIn("SHA256SUMS", text)

    def test_documented_cli_examples_on_temporary_instance(self):
        text = (ROOT / "docs/development.md").read_text()
        block = re.search(r"<!-- smoke:temporary-cli -->\n```sh\n(.*?)\n```", text, re.S)
        self.assertIsNotNone(block)
        lines = block.group(1).splitlines()
        self.assertEqual(len(lines), 3)
        with tempfile.TemporaryDirectory(prefix="artel-doc-") as directory:
            root = Path(directory).resolve()
            flags = [
                "-ldflags",
                f"-X github.com/lllypuk/artel/internal/local.ownerLockBase={root} -X main.legacyAddress=127.0.0.1:0",
            ]
            subprocess.run(
                ["go", "build", *flags, "-o", f"{root}/", "./cmd/arteld", "./cmd/artelctl"],
                cwd=ROOT, check=True, capture_output=True, timeout=90,
            )
            home = root / "home"
            home.mkdir(mode=0o700)
            empty_path = root / "no-tools"
            empty_path.mkdir()
            env = dict(os.environ, PATH=str(empty_path), HOME=str(home), XDG_CONFIG_HOME=str(home / "config"),
                       XDG_DATA_HOME=str(home / "data"))
            variables = dict(ARTELD=str(root / "arteld"), ARTELCTL=str(root / "artelctl"),
                             ARTEL_DATA=str(root / "data"), ARTEL_TOKEN=str(root / "private/owner.token"),
                             ARTEL_SOCKET=str(root / 'observer/observer.sock'),
                             ARTEL_CONFIG=str(root / 'observer/config.json'))

            def args(line):
                return shlex.split(Template(line).substitute(variables))

            daemon = subprocess.Popen(args(lines[0]), env=env, stdout=subprocess.PIPE,
                                      stderr=subprocess.PIPE, text=True)
            try:
                with selectors.DefaultSelector() as selector:
                    selector.register(daemon.stdout, selectors.EVENT_READ)
                    self.assertTrue(selector.select(timeout=15), "daemon startup timed out")
                address = daemon.stdout.readline().strip()
                self.assertRegex(address, r"^arteld: listening 127\.0\.0\.1:\d+$")
                variables["ARTEL_ENDPOINT"] = "http://" + address.removeprefix("arteld: listening ")
                for line in lines[1:]:
                    result = subprocess.run(args(line), env=env, capture_output=True, text=True, timeout=10)
                    self.assertEqual(result.returncode, 0, "documented command failed")
                    self.assertEqual(result.stderr, "")
                    data = json.loads(result.stdout)
                    if "status" in args(line):
                        self.assertEqual(data, {"status": "ok"})
                    else:
                        self.assertTrue(data["instance_id"])
                        self.assertEqual(data["event_seq"], 0)
                        for key in ("projects", "tasks", "queues"):
                            self.assertEqual(data[key], [])
                observer_block = re.search(r'<!-- smoke:observer-cli -->\n```sh\n(.*?)\n```', text, re.S)
                self.assertIsNotNone(observer_block)
                for line in observer_block.group(1).splitlines():
                    result = subprocess.run(args(line), env=env, capture_output=True, text=True, timeout=10)
                    self.assertEqual(result.returncode, 0, result.stderr)
                    self.assertEqual(result.stderr, '')
                    public = json.loads(result.stdout)
                    self.assertTrue(public)
                    config = json.loads(Path(variables['ARTEL_CONFIG']).read_text())
                    self.assertEqual(config['status'], 'confirmed')
                    secret = Path(config['token_file']).read_text().strip()
                    self.assertNotIn(secret, result.stdout + result.stderr)
                self.assertEqual(len(public['observers']), 1)
                stats_block = re.search(r"<!-- smoke:stats-cli -->\n```sh\n(.*?)\n```", text, re.S)
                self.assertIsNotNone(stats_block)
                stats_lines = stats_block.group(1).splitlines()
                self.assertEqual(len(stats_lines), 1)
                stats_result = subprocess.run(args(stats_lines[0]), env=env, capture_output=True, text=True, timeout=10)
                self.assertEqual(stats_result.returncode, 0, stats_result.stderr)
                self.assertEqual(stats_result.stderr, "")
                stats_data = json.loads(stats_result.stdout)
                self.assertTrue(stats_data["window"]["as_of"])
                self.assertEqual(stats_data["groups"], [])
                self.assertEqual(stats_data["totals"]["usage"]["acp_turns"], 0)
                self.assertIsNone(stats_data["totals"]["usage"]["input_tokens"]["total"])
                # Public liveness needs no credential; private snapshot and stats must fail safely.
                variables["ARTEL_TOKEN"] = str(root / "missing.token")
                for line, expected in zip((*lines[1:], stats_lines[0]), (0, 1, 1)):
                    result = subprocess.run(args(line), env=env, capture_output=True, text=True, timeout=10)
                    self.assertEqual(result.returncode, expected)
                    if expected:
                        self.assertEqual(result.stdout, "")
                        self.assertIn("credential unavailable or unsafe", result.stderr)
                invalid = subprocess.run([variables["ARTELCTL"], "snapshot", "--unknown"],
                                         env=env, capture_output=True, timeout=10)
                self.assertEqual(invalid.returncode, 2)
                invalid_stats = subprocess.run([variables["ARTELCTL"], "stats", "agents", "--as-of", "2026-12-12T10:00:00Z"],
                                               env=env, capture_output=True, timeout=10)
                self.assertEqual(invalid_stats.returncode, 2)
                init_help = subprocess.run([variables["ARTELCTL"], "init", "--help"],
                                           env=env, capture_output=True, text=True, timeout=10)
                self.assertEqual(init_help.returncode, 0, init_help.stderr)
                self.assertIn("Usage: artelctl init [flags]", init_help.stdout)
                self.assertIn("--approve-attach", init_help.stdout)
                preview_dir = root / "preview-empty"
                preview_dir.mkdir(mode=0o700)
                init_preview = subprocess.run(
                    [variables["ARTELCTL"], "init", "--json", "--root", str(preview_dir),
                     "--data-dir", variables["ARTEL_DATA"], "--token-file", str(root / "missing.token"),
                     "--endpoint", variables["ARTEL_ENDPOINT"]],
                    env=env, capture_output=True, text=True, timeout=10,
                )
                self.assertEqual(init_preview.returncode, 0, init_preview.stderr)
                self.assertEqual(init_preview.stderr, "")
                init_data = json.loads(init_preview.stdout)
                self.assertEqual(init_data["mode"], "preview")
                self.assertFalse(init_data["applied"])
                self.assertEqual(init_data["daemon"]["state"], "running")
                self.assertFalse(init_data["daemon"]["owner_auth_ok"])
                self.assertFalse((home / "config/artel/acp.json").exists())
            finally:
                daemon.terminate()
                try:
                    daemon.communicate(timeout=10)
                except subprocess.TimeoutExpired:
                    daemon.kill()
                    daemon.communicate(timeout=5)
            self.assertEqual(daemon.returncode, 0)
