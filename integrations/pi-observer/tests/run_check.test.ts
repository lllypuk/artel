import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { chmodSync, copyFileSync, mkdtempSync, mkdirSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { dirname, join, resolve } from "node:path";
import test from "node:test";
import { fileURLToPath } from "node:url";

const TESTS_DIR = dirname(fileURLToPath(import.meta.url));
const RUN_CHECK_SRC = resolve(TESTS_DIR, "run_check.mjs");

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
