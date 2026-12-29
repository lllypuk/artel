#!/usr/bin/env node
// Run @artel/pi-observer checks with independent branches overlapped:
// preflight -> parallel(lint, unit, build -> probe).
import { spawn } from "node:child_process";
import { existsSync } from "node:fs";
import { dirname, resolve } from "node:path";
import { fileURLToPath } from "node:url";

const pkgDir = resolve(dirname(fileURLToPath(import.meta.url)), "..");
const argv = process.argv.slice(2);
const prebuilt = argv.includes("--prebuilt");
if (argv.some((a) => a !== "--prebuilt")) {
  process.stderr.write("usage: node tests/run_check.mjs [--prebuilt]\n");
  process.exit(2);
}

const active = new Map(); // child -> exitPromise
let aborted = false;
let shuttingDown = false;

function signalGroup(pid, sig) {
  try {
    process.kill(-pid, sig);
    return true;
  } catch {
    return false;
  }
}

async function terminateAllAndExit(code) {
  if (shuttingDown) return;
  shuttingDown = true;
  aborted = true;
  const entries = [...active.entries()];
  for (const [child] of entries) {
    if (!signalGroup(child.pid, "SIGTERM")) {
      try { child.kill("SIGTERM"); } catch { /* already exited */ }
    }
  }
  const waitAll = Promise.all(entries.map(([, p]) => p));
  // Strictly longer than pty_probe.py's 1.5s grace and shorter than scripts/run-check's 5s grace.
  const timer = new Promise((r) => setTimeout(r, 3000));
  await Promise.race([waitAll, timer]);
  for (const [child] of active.entries()) {
    if (!signalGroup(child.pid, "SIGKILL")) {
      try { child.kill("SIGKILL"); } catch { /* already exited */ }
    }
  }
  await Promise.race([Promise.all([...active.values()]), new Promise((r) => setTimeout(r, 1000))]);
  process.exit(code);
}

process.on("SIGINT", () => { void terminateAllAndExit(130); });
process.on("SIGTERM", () => { void terminateAllAndExit(143); });

function runStep(name, cmd, args) {
  let resolveExit;
  const exitPromise = new Promise((r) => { resolveExit = r; });
  return new Promise((resolvePromise) => {
    if (aborted) {
      resolveExit();
      resolvePromise({ name, code: 143, out: "" });
      return;
    }
    const chunks = [];
    const child = spawn(cmd, args, {
      cwd: pkgDir,
      stdio: ["ignore", "pipe", "pipe"],
      detached: true,
    });
    active.set(child, exitPromise);
    child.stdout.on("data", (d) => chunks.push(d));
    child.stderr.on("data", (d) => chunks.push(d));
    child.on("close", (code, sig) => {
      active.delete(child);
      resolveExit();
      const rc = code !== null ? code : (sig === "SIGINT" ? 130 : 143);
      resolvePromise({ name, code: rc, out: Buffer.concat(chunks).toString("utf8") });
    });
    child.on("error", (err) => {
      active.delete(child);
      resolveExit();
      resolvePromise({ name, code: 1, out: `${name}: ${err.message}\n` });
    });
  });
}

async function main() {
  const pre = await runStep("preflight", "node", ["tests/preflight.mjs"]);
  if (pre.out) process.stdout.write(pre.out);
  if (pre.code !== 0) process.exit(pre.code);

  const buildAndProbe = async () => {
    if (!prebuilt) {
      const b = await runStep("build", "node", ["build.mjs"]);
      if (b.code !== 0) return [b];
      const p = await runStep("probe", "python3", ["-B", "tests/pty_probe.py"]);
      return [b, p];
    }
    if (!existsSync(resolve(pkgDir, "dist/index.mjs"))) {
      return [{ name: "probe", code: 1, out: "dist/index.mjs missing with --prebuilt\n" }];
    }
    return [await runStep("probe", "python3", ["-B", "tests/pty_probe.py"])];
  };

  const serial = (process.env.E2E_JOBS || "").trim() === "1";
  let results;
  if (serial) {
    const lintRes = await runStep("lint", "npm", ["run", "lint"]);
    const unitRes = await runStep("unit", "npm", ["run", "unit"]);
    const bpRes = await buildAndProbe();
    results = [lintRes, unitRes, ...bpRes];
  } else {
    const [lintRes, unitRes, bpRes] = await Promise.all([
      runStep("lint", "npm", ["run", "lint"]),
      runStep("unit", "npm", ["run", "unit"]),
      buildAndProbe(),
    ]);
    results = [lintRes, unitRes, ...bpRes];
  }

  let exitCode = 0;
  for (const r of results) {
    if (r.out) {
      (r.code === 0 ? process.stdout : process.stderr).write(r.out);
    }
    if (r.code !== 0 && exitCode === 0) {
      exitCode = r.code;
    }
  }
  process.exit(exitCode);
}

main();
