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

    def test_gitlab_matrix_classifies_real_diffs(self):
        with tempfile.TemporaryDirectory() as directory:
            checkout = Path(directory)
            env = dict(PATH="/usr/bin:/bin", HOME=directory, GIT_CONFIG_NOSYSTEM="1")
            def git(*args):
                return subprocess.check_output(
                    ["git", "-c", "user.name=CI Test", "-c", "user.email=ci@localhost",
                     "-C", directory, *args], env=env, text=True,
                ).strip()

            def commit():
                git("add", "-A")
                git("commit", "-qm", "test fixture")
                return git("rev-parse", "HEAD")

            def matrix(base, head, source="merge_request_event"):
                return subprocess.check_output(
                    ["bash", ROOT / ".gitlab/ci/matrix"], cwd=checkout, text=True, timeout=10,
                    env=dict(env, CI_PIPELINE_SOURCE=source, CI_COMMIT_SHA=head,
                             CI_COMMIT_REF_PROTECTED="true",
                             CI_MERGE_REQUEST_IID="17", CI_COMMIT_BEFORE_SHA=base,
                             CI_MERGE_REQUEST_DIFF_BASE_SHA=base),
                )

            git("init", "-q")
            (checkout / "internal/store").mkdir(parents=True)
            state = checkout / "internal/store/state.go"
            state.touch()
            readme = checkout / "README.md"
            readme.write_text("before")
            base = commit()
            readme.write_text("after")
            (checkout / "docs").mkdir()
            (checkout / "docs/screenshot.png").touch()
            docs = commit()
            self.assertIn("extends: .documents", matrix(base, docs))
            self.assertNotIn("extends: .go", matrix(base, docs))
            self.assertIn('ARTEL_CI_CACHE_SCOPE: "main"', matrix(base, docs, "push"))
            state.unlink()
            storage = commit()
            self.assertIn('ARTEL_CI_STORAGE: "1"', matrix(docs, storage))
            self.assertNotIn("research-vm:", matrix(docs, storage))
            (checkout / ".gitlab-ci.yml").touch()
            ci = commit()
            self.assertIn("research-vm:", matrix(storage, ci))
            self.assertIn('ARTEL_CI_STORAGE: "0"', matrix(storage, ci))
            mixed = matrix(base, ci)
            self.assertIn('ARTEL_CI_CACHE_SCOPE: "mr-17"', mixed)
            self.assertIn('ARTEL_CI_STORAGE: "1"', mixed)
            self.assertIn("research-vm:", mixed)
            self.assertIn('ARTEL_CI_AUTHORITY: "1"', matrix("0" * 40, ci))

    def test_gitlab_host_runs_all_packages_and_filters_only_research(self):
        script = (ROOT / ".gitlab/ci/go").read_text()
        stubs = """
            pinned-lint() {
                if [[ "$1" == version ]]; then
                    echo 'golangci-lint has version 2.16.0'
                else
                    echo "lint $*" >> "$TRACE"
                    test "${CASE:-}" != lint-error
                fi
            }
            gofmt() { :; }
            python3() { :; }
            go() {
                case "$*" in
                    version) echo 'go version go1.27.5 linux/amd64' ;;
                    'env GOVERSION GOOS GOARCH') printf '%s\\n' go1.27.5 linux amd64 ;;
                    'mod download -json')
                        echo "$*" >> "$TRACE"
                        test "${CASE:-}" != download-error
                        ;;
                    'mod verify')
                        echo "$*" >> "$TRACE"
                        test "${CASE:-}" != verify-error
                        ;;
                    'list ./...')
                        printf '%s\\n' repo/internal/app repo/internal/acp repo/new
                        test "${CASE:-}" != list-error
                        ;;
                    'list ./internal/acp') echo repo/internal/acp ;;
                    'list ./internal/app') echo "repo/internal/${CASE:-app}" ;;
                    test*) echo "$*" >> "$TRACE" ;;
                    'build ./cmd/...')
                        echo "$*" >> "$TRACE"
                        test "${CASE:-}" != build-error
                        ;;
                    *) return 2 ;;
                esac
            }
        """
        result, trace = run_ci_shell(script, stubs, GOLANGCI_LINT="pinned-lint", ARTEL_CI_STORAGE="1")
        self.assertEqual(result.returncode, 0, result.stderr)
        preparation = ["mod download -json", "mod verify", "build ./cmd/...", "lint run --timeout=12m ./..."]
        self.assertEqual(trace[:len(preparation)], preparation)
        trace = trace[len(preparation):]
        self.assertEqual(trace[0], "test repo/new")
        self.assertIn("TestRunResearchBlocksManagedWorktreesRootExposure", trace[1])
        self.assertTrue(trace[1].endswith("$ ./internal/acp"))
        self.assertIn("TestResearchExecutorCancelReapsDescendantsAndCleansUp", trace[2])
        self.assertTrue(trace[2].endswith("$ ./internal/app"))
        self.assertTrue(all("-count" not in invocation for invocation in trace[:3]))
        self.assertIn("-race -count=1 -timeout=20m ./internal/store -run", trace[3])
        self.assertEqual(len(trace), 4)
        for case, expected in (("download-error", preparation[:1]), ("verify-error", preparation[:2]),
                               ("build-error", preparation[:3]), ("lint-error", preparation),
                               ("list-error", preparation), ("missing", preparation)):
            result, trace = run_ci_shell(script, stubs, GOLANGCI_LINT="pinned-lint", CASE=case)
            self.assertNotEqual(result.returncode, 0)
            self.assertEqual(trace, expected)

    def test_gitlab_dind_requires_independent_guest_success(self):
        setup = """
            root="$TMPDIR/checkout"
            mkdir -p "$root/.github/ci" "$root/.gitlab/ci"
            cp .github/ci/research-vm.Dockerfile "$root/.github/ci/"
            cp .gitlab/ci/research-vm-guest "$root/.gitlab/ci/"
            printf artifact > "$root/research-tests.tar"
            cd "$root"
        """
        script = setup + (ROOT / ".gitlab/ci/research-vm").read_text()
        stubs = """
            docker() {
                [[ -z "${DOCKER_CONTEXT:-}" ]] || return 2
                local mode other
                if [[ "$1" == build ]]; then
                    local inputs="${@: -1}"
                    [[ "$*" == *" --file .github/ci/research-vm.Dockerfile "* &&
                       -f .github/ci/research-vm.Dockerfile &&
                       -d "$inputs/go" && -d "$inputs/modules" &&
                       -f "$inputs/research-vm-guest" &&
                       "$(cat "$inputs/source.tar")" == artifact ]] || return 2
                    echo build >> "$TRACE"
                    return
                fi
                [[ "$1" == run && "$*" == *" --network=none --cap-drop=ALL "* &&
                   "$*" == *" --security-opt=no-new-privileges --user 2000:2000 "* &&
                   "$*" == *" -accel tcg,thread=multi "* ]] || return 2
                case "$*" in
                    *" 52m "*" lsm=landlock artel_ci=supported "*) mode=supported; other=unavailable ;;
                    *" 15m "*" lsm=capability artel_ci=unavailable "*) mode=unavailable; other=supported ;;
                    *) return 2 ;;
                esac
                echo "$mode" >> "$TRACE"
                if [[ "$mode" == "$FAILED_BOOT" ]]; then
                    case "$FAILURE" in
                        missing) return 33 ;;
                        foreign) echo "ARTEL_CI_PASS $other"; return 33 ;;
                        duplicate) echo "ARTEL_CI_PASS $mode" ;;
                        timeout) echo "ARTEL_CI_PASS $mode"; return 124 ;;
                    esac
                fi
                printf 'ARTEL_CI_PASS %s\\r\\n' "$mode"
                return 33
            }
            tee() {
                command tee "$@"
                [[ "$FAILURE" != tee || "$1" != *"/$FAILED_BOOT.log" ]]
            }
        """
        cases = [("", "")] + [
            (mode, failure)
            for mode in ("supported", "unavailable")
            for failure in ("missing", "foreign", "duplicate", "timeout", "tee")
        ]
        for mode, failure in cases:
            with self.subTest(mode=mode, failure=failure):
                result, trace = run_ci_shell(
                    script, stubs, FAILED_BOOT=mode, FAILURE=failure, DOCKER_CONTEXT="default",
                    DOCKER_HOST="tcp://docker:2376", DOCKER_TLS_VERIFY="1",
                    DOCKER_CERT_PATH="/certs/client",
                )
                self.assertEqual(trace, ["build", "supported", "unavailable"], result.stderr)
                self.assertEqual(result.returncode == 0, not failure, result.stderr)
                if mode:
                    self.assertIn(f"Guest {mode} failed", result.stderr)

    def test_gitlab_guest_rejects_empty_and_skipped_tests(self):
        setup = """
            mkdir -p "$TMPDIR/acp" "$TMPDIR/app"
            echo AcpScenario > "$TMPDIR/acp/research.tests"
            echo AppScenario > "$TMPDIR/app/research.tests"
        """
        script = setup + (ROOT / ".gitlab/ci/research-vm-guest").read_text()
        stubs = """
            mount() { :; }
            mkdir() { if [[ "$*" != "-p /dev/shm" ]]; then command mkdir "$@"; fi; }
            ip() { :; }
            sed() { echo "$MODE"; }
            python3() { cat >/dev/null; }
            cd() { builtin cd "$TMPDIR/${1##*/}"; }
            setpriv() {
                local flags="$*"
                if [[ "$flags" == *" sh -eu -c "* ]]; then return 0; fi
                [[ "$flags" == *" ./research.test -test.v "* ]] || return 2
                if [[ "$MODE" == unavailable ]]; then
                    [[ "$flags" == *" ARTEL_CI_NO_LANDLOCK=1 "* ]] || return 2
                    if [[ "$PWD" == */acp ]]; then
                        echo '--- PASS: TestRunResearchFailsClosedBeforeStartWhenIsolationUnavailable (0.00s)'
                        if [[ "$FAILURE" != missing ]]; then
                            echo '    --- PASS: TestRunResearchFailsClosedBeforeStartWhenIsolationUnavailable/preflight_probe_unavailable (0.00s)'
                        fi
                    else
                        echo '--- PASS: TestResearchExecutorIsolationFailureBlocksBeforeStart (0.00s)'
                    fi
                    return
                fi
                if [[ "$FAILURE" == missing ]]; then return 0; fi
                if [[ "$FAILURE" == skip ]]; then echo '--- SKIP: AcpScenario/sub (0.00s)'; fi
                printf '%s\\n' "--- PASS: $(cat research.tests) (0.00s)"
            }
        """
        for mode, failure in (("supported", ""), ("supported", "missing"),
                              ("supported", "skip"), ("unavailable", ""),
                              ("unavailable", "missing")):
            with self.subTest(mode=mode, failure=failure):
                result, _ = run_ci_shell(script, stubs, MODE=mode, FAILURE=failure)
                self.assertEqual(result.returncode == 0, not failure, result.stdout + result.stderr)
                self.assertEqual(f"ARTEL_CI_PASS {mode}" in result.stdout, not failure)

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
