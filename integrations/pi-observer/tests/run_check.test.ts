import assert from "node:assert/strict";
import { spawn, spawnSync } from "node:child_process";
import { chmodSync, copyFileSync, existsSync, mkdtempSync, mkdirSync, readdirSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { dirname, join, resolve } from "node:path";
import test from "node:test";
import { fileURLToPath } from "node:url";

const TESTS_DIR = dirname(fileURLToPath(import.meta.url));
const RUN_CHECK_SRC = resolve(TESTS_DIR, "run_check.mjs");
const PTY_PROBE_SRC = resolve(TESTS_DIR, "pty_probe.py");

test("run_check.mjs serializes branches when E2E_JOBS=1", () => {
  const root = mkdtempSync(join(tmpdir(), "artel-obs-serial-"));
  try {
    const pkgDir = join(root, "pkg");
    const testsDir = join(pkgDir, "tests");
    const fakeBin = join(root, "bin");
    mkdirSync(testsDir, { recursive: true, mode: 0o700 });
    mkdirSync(fakeBin, { recursive: true, mode: 0o700 });
    copyFileSync(RUN_CHECK_SRC, join(testsDir, "run_check.mjs"));

    const lockFile = join(root, "active.lock");
    const traceFile = join(root, "trace.log");

    writeFileSync(join(testsDir, "preflight.mjs"), "process.exit(0);\n");
    writeFileSync(join(pkgDir, "build.mjs"), `
import { openSync, closeSync, unlinkSync, appendFileSync } from "node:fs";
const fd = openSync(${JSON.stringify(lockFile)}, "wx");
appendFileSync(${JSON.stringify(traceFile)}, "build:start\\n");
await new Promise(r => setTimeout(r, 60));
appendFileSync(${JSON.stringify(traceFile)}, "build:end\\n");
closeSync(fd);
unlinkSync(${JSON.stringify(lockFile)});
`);
    writeFileSync(join(testsDir, "pty_probe.py"), `
import os, time
assert os.environ.get("E2E_JOBS") == "1", os.environ.get("E2E_JOBS")
fd = os.open(${JSON.stringify(lockFile)}, os.O_CREAT | os.O_EXCL | os.O_WRONLY)
with open(${JSON.stringify(traceFile)}, "a") as fh: fh.write("probe:start\\n")
time.sleep(0.06)
with open(${JSON.stringify(traceFile)}, "a") as fh: fh.write("probe:end\\n")
os.close(fd)
os.unlink(${JSON.stringify(lockFile)})
`);
    const fakeNpm = join(fakeBin, "npm");
    writeFileSync(fakeNpm, `#!/usr/bin/env python3
import os, sys, time
step = sys.argv[-1]
fd = os.open(${JSON.stringify(lockFile)}, os.O_CREAT | os.O_EXCL | os.O_WRONLY)
with open(${JSON.stringify(traceFile)}, "a") as fh: fh.write(f"{step}:start\\n")
time.sleep(0.06)
with open(${JSON.stringify(traceFile)}, "a") as fh: fh.write(f"{step}:end\\n")
os.close(fd)
os.unlink(${JSON.stringify(lockFile)})
`);
    chmodSync(fakeNpm, 0o755);

    const res = spawnSync(process.execPath, [join(testsDir, "run_check.mjs")], {
      cwd: pkgDir,
      env: { ...process.env, PATH: `${fakeBin}:${process.env.PATH ?? "/usr/bin:/bin"}`, E2E_JOBS: "1" },
      encoding: "utf8",
      timeout: 15000,
    });
    assert.equal(res.status, 0, res.stdout + res.stderr);
    const events = readFileSync(traceFile, "utf8").trim().split("\n");
    assert.deepEqual(events, [
      "lint:start", "lint:end",
      "unit:start", "unit:end",
      "build:start", "build:end",
      "probe:start", "probe:end",
    ]);
  } finally {
    rmSync(root, { recursive: true, force: true });
  }
});

test("pty_probe.py serial mode stops whole unittest suite on SIGTERM without starting later tests", async () => {
  const root = mkdtempSync(join(tmpdir(), "artel-pty-serial-term-"));
  try {
    const tmp = join(root, "tmp");
    mkdirSync(tmp, { mode: 0o700 });
    const startedFile = join(root, "test_a.started");
    const laterFile = join(root, "test_b.started");
    const harness = join(root, "serial_harness.py");
    // Reuse the exact __main__ signal-handling logic from pty_probe.py in a tiny stubbed Lifecycle suite.
    const src = readFileSync(PTY_PROBE_SRC, "utf8");
    const mainIdx = src.indexOf("if __name__ == '__main__':");
    assert.ok(mainIdx > 0, "pty_probe.py __main__ guard not found");
    const mainBlock = src.slice(mainIdx);
    writeFileSync(harness, `
import os, signal, time, unittest
from pathlib import Path

def _run_parallel_probes():
    raise AssertionError("parallel mode must not run with E2E_JOBS=1")

class StubSuite(unittest.TestCase):
    def test_a_first(self):
        Path(${JSON.stringify(startedFile)}).write_text("1")
        time.sleep(30)

    def test_b_must_not_run(self):
        Path(${JSON.stringify(laterFile)}).write_text("ran")

${mainBlock}
`);
    const child = spawn("python3", ["-B", harness], {
      env: { ...process.env, E2E_JOBS: "1", TMPDIR: tmp },
      stdio: ["ignore", "pipe", "pipe"],
    });
    const exitPromise = new Promise<{ code: number | null; sig: NodeJS.Signals | null }>((res) => {
      child.on("close", (code, sig) => res({ code, sig }));
    });
    const deadline = Date.now() + 5000;
    while (!existsSync(startedFile) && Date.now() < deadline) {
      await new Promise((r) => setTimeout(r, 30));
    }
    assert.ok(existsSync(startedFile), "first serial test did not start");
    child.kill("SIGTERM");
    const exited = await Promise.race([
      exitPromise,
      new Promise<null>((r) => setTimeout(() => r(null), 5000)),
    ]);
    assert.ok(exited !== null, "serial pty_probe did not exit promptly after SIGTERM");
    assert.equal(exited.code, 143);
    assert.equal(existsSync(laterFile), false, "later serial test ran after SIGTERM");
    assert.deepEqual(readdirSync(tmp), []);
  } finally {
    rmSync(root, { recursive: true, force: true });
  }
});
