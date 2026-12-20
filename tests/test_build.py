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

    def test_pre_mr_requires_vm_for_risk_and_rejects_checkout_drift(self):
        with tempfile.TemporaryDirectory() as directory:
            temp = Path(directory)
            checkout = temp / "checkout"
            scripts = checkout / "scripts"
            scripts.mkdir(parents=True)
            (scripts / "pre-mr").write_text((ROOT / "scripts/pre-mr").read_text())
            (scripts / "research-vm").write_text('echo vm >> "$TRACE"\n')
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
            (checkout / "internal/acp").mkdir(parents=True)
            risk = checkout / "internal/acp/isolation.go"
            risk.touch()
            app_entry = checkout / "internal/app/acp_test.go"
            app_entry.parent.mkdir()
            app_entry.touch()
            readme = checkout / "README.md"
            readme.write_text("before")
            base = commit()
            readme.write_text("after")
            docs = commit()
            check(base, ["verify", "check"])
            app_entry.write_text("// TestMain starts the research supervisor\n")
            supervisor = commit()
            check(docs, ["verify", "check", "vm"])
            risk.rename(checkout / "moved.go")
            commit()
            check(supervisor, ["verify", "check", "vm"])
            check("missing-main", ["verify", "check", "vm"])
            check("--vm-only", ["verify", "vm"])
            check(docs, ["verify", "check"], drift="untracked", status=1)
            (checkout / "untracked").unlink()
            check(docs, ["verify", "check"], drift="head", status=1)

    def test_local_kvm_requires_independent_guest_success(self):
        script = (ROOT / "scripts/research-vm").read_text()
        stubs = """
            readelf() {
                if [[ "$1" == -h ]]; then
                    echo "Advanced Micro Devices X86-64"
                elif [[ "$FAILURE" == dynamic ]]; then
                    echo INTERP
                fi
            }
            go() {
                [[ "$*" == "test -c -o "* && "$CGO_ENABLED:$GOOS:$GOARCH" == 0:linux:amd64 ]] || return 2
                cat > "$4" <<'STUB'
#!/bin/bash
cat "$(dirname "$0")/research.tests"
STUB
                chmod +x "$4"
            }
            podman() {
                local mode other
                if [[ "$1" == info ]]; then
                    if [[ "$FAILURE" == rootful ]]; then echo false; else echo true; fi
                    return
                fi
                if [[ "$1" == build ]]; then
                    local inputs="${@: -1}"
                    [[ "$*" == *" --http-proxy=false --layers "* &&
                       "$*" == *" --file .github/ci/research-vm.Dockerfile "* &&
                       -f .github/ci/research-vm.Dockerfile &&
                       -d "$inputs/go" && -d "$inputs/modules" &&
                       -f "$inputs/research-vm-guest" && "$*" == *" --iidfile "* ]] || return 2
                    tar -tf "$inputs/source.tar" > "$TMPDIR/archive"
                    for file in internal/acp/research.test internal/app/research.test \
                        internal/acp/research.tests internal/app/research.tests \
                        internal/acp/testdata/research_agent.py \
                        internal/acp/testdata/agent.py; do
                        grep -Fxq "$file" "$TMPDIR/archive" || return 2
                    done
                    echo local-image > "${@: -2:1}"
                    echo build >> "$TRACE"
                    return
                fi
                [[ "$1" == run && "$*" == *" --network=none --cap-drop=ALL "* &&
                   "$*" == *" --device=/dev/kvm "* && "$*" == *" --user=2000:2000 "* &&
                   "$*" == *" --group-add=keep-groups "* &&
                   "$*" == *" --entrypoint timeout local-image "* &&
                   "$*" == *" -accel kvm -cpu host "* && "$*" != *" --privileged "* ]] || return 2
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
        cases = [("", ""), ("", "rootful"), ("", "dynamic")] + [
            (mode, failure)
            for mode in ("supported", "unavailable")
            for failure in ("missing", "foreign", "duplicate", "timeout", "tee")
        ]
        for mode, failure in cases:
            with self.subTest(mode=mode, failure=failure):
                result, trace = run_ci_shell(
                    script, stubs, FAILED_BOOT=mode, FAILURE=failure,
                )
                boots = [] if failure in ("rootful", "dynamic") else ["build", "supported", "unavailable"]
                self.assertEqual(trace, boots, result.stdout + result.stderr)
                self.assertEqual(result.returncode == 0, not failure, result.stderr)
                if mode:
                    self.assertIn(f"Guest {mode} failed", result.stderr)

    def test_local_guest_rejects_empty_and_skipped_tests(self):
        setup = """
            mkdir -p "$TMPDIR/acp" "$TMPDIR/app"
            echo AcpScenario > "$TMPDIR/acp/research.tests"
            echo AppScenario > "$TMPDIR/app/research.tests"
        """
        script = setup + (ROOT / "scripts/research-vm-guest").read_text()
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
                    elif [[ "$flags" == *"TestEpicResearchQueueLiveLandlockAdapter"* ]]; then
                        echo '--- PASS: TestEpicResearchQueueLiveLandlockAdapter (0.00s)'
                    elif [[ "$flags" == *"TestEpicResearchQueueLiveNativeAdapter"* ]]; then
                        if [[ "$FAILURE" != missing-native ]]; then
                            echo '--- PASS: TestEpicResearchQueueLiveNativeAdapter (0.00s)'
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
                              ("unavailable", "missing"), ("unavailable", "missing-native")):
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
