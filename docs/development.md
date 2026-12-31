# Developing Artel

Artel v3 runs autonomous requests for its owner through a local daemon and CLI. Use the [isolated CLI example](#isolated-cli-example) to start the service, then [configure ACP and submit a request](#autonomous-requests-through-acp). Manual projects and tasks, Pi observation and owner-enabled delivery to an existing Pi session are also available. This stable development contract and the [project instructions](../AGENTS.md) describe the current implementation.

## Toolchain and gates

Use Go 1.27.5, golangci-lint 2.16.0, make and Python 3.
`make preflight` checks the toolchain. Set `GOLANGCI_LINT` to a private pinned
binary and `GOTOOLCHAIN=go1.27.5` when using a newer host Go.
Observer development additionally requires Node >=22.23.2, npm, pinned Pi 1.5.2
and Linux Python PTY support. Install dependencies only in this workspace:
`npm --prefix integrations/pi-observer ci --ignore-scripts`. The lockfile pins
Pi, TypeScript, esbuild and transitive dependencies. `make observer-build` checks
versions and bundles Artel code, leaving only Node built-ins and the public Pi
API external. No runtime Pi/Node dependency is added to daemon/CLI.

- After each code change: `make lint test`.
- Task minimum: `make lint test build`, plus task-specific gates.
- Full acceptance: `make check` (`scripts/run-check`: lint, Python tests, `-race` Go tests across all packages, build, observer lint/unit/public SDK/PTY, service/CLI recovery, ACP request, stats, notifications, callbacks, block-reactions, and TUI PTY E2E acceptance).
- Before commit: `git diff --check`, content review and secret/privacy review.

`make test` runs Python unit/documentation CLI smoke tests and the standard Go test suite via `scripts/run-go-tests`. Both `make test` and `make test-race` run `go test` on testless packages (preserving Go's default `vet` checks), compile each testable package once, share a single-run private blank SQLite template and `artel_e2e` binary cache, and shard heavy packages across independent OS processes while proving every discovered top-level `Test*`/`Example*`/`Fuzz*` target actually ran (set `ARTEL_TEST_WORKERS=1` for sequential `go test -p=1 -parallel=1`). In `--race` mode, `scripts/run-go-tests` disables `-race` instrumentation only inside the third-party transpiled-C SQLite runtime packages (`modernc.org/sqlite/lib`, `modernc.org/libc`, `modernc.org/memory`) while keeping 100% of Artel packages (`github.com/lllypuk/artel/...`), Go stdlib, and the `modernc.org/sqlite` driver wrapper under `-race`.
`make check` runs `scripts/run-check`, which scrubs internal test cache env variables, builds one single-run `@artel/pi-observer` bundle and `artel_e2e` binary cache, runs lint, build, Python tests, `observer-check`, and all seven E2E targets concurrently (auto-sizing `E2E_JOBS` to the host CPU up to 12 in `make check` and up to 16 in standalone `scripts/e2e`; set `E2E_JOBS=1` for strictly sequential execution across check steps, observer checks, and E2E suites), and then runs the full Go suite once via `test-race` without duplicating the standard Go pass (standalone `make test` remains standard for `make lint test` and CI). Every concurrent E2E fixture is isolated behind its own private `0700` binary directory (`ownerLockBase` resolved from the `artel_e2e` binary path).
`make test-e2e` exercises the service, CLI and pinned observer, including an intentional failure and cleanup probe.

## GitLab CI

A single job runs for merge requests and pushes to `main`. When `main` is the
source of an open MR, its push is checked by the MR pipeline. Before running
`bash scripts/gitlab-check`, the job runs `go mod download golang.org/x/sys` to
fetch only the pinned `v0.51.0` dependency declared in `go.mod`/`go.sum`.
`bash scripts/gitlab-check` then runs offline with `GOPROXY=off`, checking
formatting, Python tests and documentation links, and running the Go tests in
`internal/domain` and `internal/local`. To run the same checks locally with Go
1.27.5, Python 3, Git and make from an empty module cache, prepare the pinned
dependency with `GOWORK=off go mod download golang.org/x/sys` (using `GOWORK=off`
avoids interference from an external `go.work`) before running
`bash scripts/gitlab-check`. The documentation CLI smoke runs as part of the
full local checks.

## Local verification before a GitLab MR

From the repository, check out the exact committed revision you intend to
submit and make sure the intended main base is available locally. Run this
command before opening the MR, substituting the intended main ref or commit
when it differs from `origin/main`.

```sh
bash scripts/pre-mr origin/main
```

The command requires a clean working tree, pins HEAD and the resolved base,
and checks the tree and HEAD again after verification steps. It runs
`go mod verify` and `make check` (including lint, Python tests, `-race` tests
across all Go packages including `internal/acp` and `internal/app`, builds,
observer checks, and all end-to-end acceptance suites directly on Linux without
booting research VMs).

## Single local daemon and upgrades

A normal Linux build reserves one daemon per OS user. Changing `--listen`,
`--data-dir`, `--token-file`, HOME or XDG paths does not change that scope.
`arteld` also holds `daemon.lock` in its data directory for the lifetime of the
database and workers. A second launch reports a conflict. Use the existing
instance if it is the one you intended to use. Closing a CLI or TUI leaves
the daemon running.

The private directory `/tmp/artel-owner-<UID>` holds the owner lock and the last
published `instance.json` with the loopback address, database UUID, discovery
protocol version and certificate fingerprint. A restart preserves the database
UUID and generates a new certificate. The record can outlive a stopped or
crashed daemon. Artel clients verify the certificate, database identity and
protocol version before sending HTTP data. Use the discovered address or select
it with `--endpoint`. A legacy `http://127.0.0.1:PORT` flag still selects the
same loopback address, and the connection uses HTTPS. A long-lived client
reconnects to a restarted daemon at the same address when discovery confirms
the same database.

ACP grants carry the daemon identity, so isolated role homes have no dependency
on the owner's token or configuration. Previously issued manual grants and
existing scoped binding tokens work with the same database and owner token
after the upgrade when the client can use the owner's local discovery.
Issue a fresh manual grant for use without access to discovery. The Pi
observer and delivery connection continues over its private Unix socket.

For upgrades from a binary without the owner lock, startup checks the selected
data directory, the XDG and home-relative default data directories when present,
the selected address, and `127.0.0.1:7331`. A legacy daemon started with an
unrelated custom port and data directory can be outside those checks. Before
upgrading, identify the previous process and its original arguments, stop it
manually, preserve its data and credential paths, and start the updated pair
with those paths once the old process has exited. Upgrade `arteld`,
`artelctl`, `arteltui` and the CLI selected by ACP profiles together. Keep the
original binaries and a backup of the stopped daemon's data and credential
paths until you have checked `artelctl status --json`, `snapshot --json`
and your bindings on the updated pair. When upgrading across schema **v36** (`review_flow_v1`),
**v37** (flow tables), **v38** (ACP handoff recovery tables), **v39** (acceptance checks, including an FK-safe `block_reactions` rebuild), **v40** (follow-up continuations and worktree cleanup, including an FK-safe `request_workspaces` rebuild), and **v41** (optional `Request` plan approval proposals/research attempts and `plan_*` events), existing clean databases
upgrade in place without rewriting historical request outcomes or backfilling prior
rows; older binaries fail closed against newer schemas (v36–v41), and
rolling back requires restoring the pre-upgrade backup together with the
matching older binaries. The operating system
releases the locks when the process exits. Leave the lock files in place.

## Isolated CLI example

Build with `make build`. To try a disposable instance, use an account without
an active daemon, or start a fixture shell with `./scripts/with-test-binaries sh`.
The fixture shell builds temporary binaries with their own lock scope and
deletes them when the shell exits. Set these variables in the daemon shell.

```sh
ARTEL_TMP=$(mktemp -d)
chmod 700 "$ARTEL_TMP"
export ARTEL_TMP
export HOME="$ARTEL_TMP/home"
export XDG_CONFIG_HOME="$HOME/config" XDG_DATA_HOME="$HOME/data"
mkdir -m 700 "$HOME"
export ARTELD="${ARTEL_TEST_BIN_DIR:-$PWD/build/bin}/arteld" ARTELCTL="${ARTEL_TEST_BIN_DIR:-$PWD/build/bin}/artelctl"
export ARTEL_DATA="$ARTEL_TMP/data" ARTEL_TOKEN="$ARTEL_TMP/private/owner.token"
printf 'ARTEL_TMP=%s\n' "$ARTEL_TMP"
```

Run the first command below in Shell 1. It stays in the foreground and prints
`arteld: listening 127.0.0.1:PORT` without the credential. In Shell 2 (the owner
CLI shell), set `ARTEL_TMP` to the exact printed directory path (do not run
`mktemp -d` again), export the same derived variables plus
`ARTEL_ENDPOINT=https://127.0.0.1:PORT` using the reported port, and run the two
CLI commands. If you started a fixture shell, copy its `ARTEL_TEST_BIN_DIR`
value into Shell 2 before setting the binary paths. The test harness supplies these variables and captures the actual
ephemeral port automatically.

<!-- smoke:temporary-cli -->
```sh
"$ARTELD" --data-dir "$ARTEL_DATA" --token-file "$ARTEL_TOKEN" --listen 127.0.0.1:0
"$ARTELCTL" status --json --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN"
"$ARTELCTL" snapshot --json --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN"
```

Expected status: `{"status":"ok"}`. A fresh snapshot contains an `instance_id`,
`event_seq: 0` and empty `projects`, `tasks`, `queues` arrays. The CLI reads the
credential itself; never use token contents in arguments, logs or URLs. Missing
credentials make snapshot fail nonzero; public status still works. Unsupported
arguments exit 2; transport/auth/protocol failures exit 1.

Stop the foreground daemon with Ctrl+C
before removing only this example's temporary directory. Never use broad pkill,
remove an existing data directory, or read another installation's token.

## Autonomous requests through ACP

`make test-acp-e2e` builds the service and CLI and exercises them with two local fixture profiles, a temporary fake `revmux`, temporary Git repositories and private homes. It covers the full owner CLI onboarding path (`artelctl projects register` for both `coordinator` and `--review-mode revmux`, `projects list --root` ID lookup without `snapshot`, non-executing `projects readiness --project` exit `3` / `ready=false` before `--acp-config` and exit `0` / `ready=true` after daemon restart with zero adapter/revmux launches before `requests create`, zero config-secret leakage, and rejection of agent grants), real developer-coordinator dialogue and a review return, the corrected commit, a daemon killed during submission, owner choices while independent requests take the project's slot, coordinator/developer autonomy scenarios (an unambiguous single-card agreed CLI request finishing in three turns without an artificial clarification exchange or owner pause, plus a substantive public-behavior choice that waits without blocking ready work, continues on owner answer, splits dependent cards, and reuses the confirmed decision across the dependent card without a second `ask` while recording the rationale in the channel), selective pre-implementation planning consultation (a complex request where the coordinator creates a `planned` card with `--consultation`, asks a risk question through the channel, core blocks premature `planned -> development` and developer self-approval while the developer inspects the repository and replies cleanly without a false block, the coordinator revises the card decision and authorizes development via `approve-card`, and the developer then implements the revised plan while the ordinary direct path still completes in three turns without consultation), bounded pre-prompt transient setup retry recovery across both roles (single prompt delivery without restart or false `work_blocked`, queue fairness while waiting in `setup_retry_backoff`, durable retry budget across daemon restart, exhaustion into one `work_blocked`, HTTP `401` rejection of stale per-claim grants, immediate blocking on permanent config errors, and zero auto-retry on post-prompt timeout), isolated per-request worktrees across interleaved A/B requests editing the same file over a daemon restart while keeping dirty owner edits untouched, retained branches and results, unsplit role `profile_key` metrics, workspace loss without directory recreation or blind adapter retries across restart, and mandatory `revmux` review (three cards plus an integration commit reviewed in one `hybrid` minor-only exit-1 run, a `major` finding returning a card from `done` to `development` and confirming with `hybrid-final`, an explicit `--retry-of` after a `degraded` report, CLI role boundaries, and `review_required` visibility), and per-project parallel request scheduling (a single project with `max_concurrent_requests: 2` and three independent requests proving overlapping active turns in project metrics, third-request queueing and takeover on owner decision wait, hard-restart recovery with zero duplicate work and strict isolation of worktrees/branches/channels/decisions/events/notifications/results, plus zero ACP/`revmux` overlap under default limit `1`). This target runs as part of `make check`. It requires Git and the base toolchain. The live adapter versions and negotiated settings are recorded in the [profile experiment](experiments/acp-first-request/README.md).

### Register the project and prepare profiles

Start the isolated daemon in **Shell 1** from the [isolated CLI example](#isolated-cli-example) without `--acp-config` first:

```sh
# Shell 1 (daemon shell, using ARTEL_TMP from the isolated CLI example)
"$ARTELD" --data-dir "$ARTEL_DATA" --token-file "$ARTEL_TOKEN" --listen 127.0.0.1:0
```

In **Shell 2** (the owner CLI shell, from the repository root), set `ARTEL_TMP` to the **exact** absolute path printed by Shell 1 (never run `mktemp -d` a second time), copy `ARTEL_TEST_BIN_DIR` if Shell 1 started a fixture shell with `./scripts/with-test-binaries sh`, derive the shared paths from it, and set `ARTEL_ENDPOINT=https://127.0.0.1:PORT` from Shell 1's `arteld: listening ...` line and `REPO` to an absolute path to a trusted local Git repository that already has a committed `HEAD` and local commit identity configured (an unborn repository or non-Git directory fails readiness and blocks request worktree preparation):

```sh
# Shell 2 (owner CLI shell — reuse the exact ARTEL_TMP printed by Shell 1)
export ARTEL_TMP="<EXACT_ARTEL_TMP_FROM_SHELL_1>"
export ARTELCTL="${ARTEL_TEST_BIN_DIR:-$PWD/build/bin}/artelctl"
export ARTEL_TOKEN="$ARTEL_TMP/private/owner.token"
export ACP_CONFIG="$ARTEL_TMP/private/acp.json"
export ARTEL_ENDPOINT="https://127.0.0.1:<PORT>"
export REPO="/absolute/path/to/your/local-git-repo"
```

All `artelctl projects` commands are owner-only (`--token-file`; agent grants are rejected with exit `1` on HTTP `401`, and `--agent-file` is rejected with exit `2`) and output machine-readable JSON to stdout without direct HTTP calls, SQLite access, or UUID guessing.

1. **Register the project once** with your chosen review mode (`REVIEW_MODE=coordinator` by default, or `REVIEW_MODE=revmux` to require external `revmux` review before request closure—see [Enable mandatory revmux review (Artel pilot)](#enable-mandatory-revmux-review-artel-pilot) for the `review` config block to add before restarting `arteld`). Do not register the same active `$REPO` path twice. Registration only creates the durable project record—it does not verify Git, ACP profiles, or `revmux` readiness. If a network error, HTTP `5xx`, or stdout write error leaves the outcome uncertain, retry with the `--request-id <UUID>` printed to stderr:

```sh
REVIEW_MODE=coordinator # or revmux for mandatory external review (configure review block below before restarting)
REG_JSON=$("$ARTELCTL" projects register \
  --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN" \
  --name "ACP pilot" --root "$REPO" --review-mode "$REVIEW_MODE") && \
  PROJECT=$(printf '%s\n' "$REG_JSON" | jq -r .id)
```

2. **Look up an existing or registered project ID** without loading `/v1/snapshot` via `artelctl projects list` (`--root`, `--name`, optional `--include-archived`; active projects only by default). `--root` resolves existing symlinks; if the local checkout directory later disappears, `--root` still matches by the stored canonical path or by a remaining symlink to the deleted checkout (a direct symlink with an absolute or relative target, or a symlinked parent directory; if the symlink itself was also removed, look up by the stored canonical path, `--name`, or unfiltered `projects list`):

```sh
LIST_JSON=$("$ARTELCTL" projects list \
  --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN" --root "$REPO") && \
  PROJECT=$(printf '%s\n' "$LIST_JSON" | jq -er 'if (.items | length) == 1 then .items[0].id else error("expected 1 project") end')
```

3. **Check pre-configuration readiness (read-only)**. `artelctl projects readiness` performs local read-only checks without launching adapters, models, `revmux`, or creating Git worktrees. When the project exists (HTTP `200`) and `ready=false`, it prints the full JSON report to stdout and exits `3` (stderr empty); when `ready=true`, it prints the full JSON report and exits `0`. API/auth/transport/404 errors exit `1`; invalid arguments exit `2`. Before `--acp-config` is loaded, exit `3` with `acp_config_not_loaded` is expected while `checks.workspace` already verifies Git, `HEAD`, and worktree constraints:

```sh
set +e
PRE_JSON=$("$ARTELCTL" projects readiness \
  --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN" --project "$PROJECT")
PRE_RC=$?
set -e
printf 'pre-config readiness exit=%d\n' "$PRE_RC"
case "$PRE_RC" in
  0|3) printf '%s\n' "$PRE_JSON" | jq '{ready, project, configured, checks, unverified, delivery_boundary}' ;;
  *)   echo "readiness check failed (exit $PRE_RC)" >&2; exit "$PRE_RC" ;;
esac
```

Readiness reports keep declared settings (`configured`), locally verified facts (`checks`), explicitly unverified runtime conditions (`unverified`), and the local delivery boundary (`delivery_boundary`) separate:
- `checks` inspects project archive status, read-only Git repository / `HEAD` / object format / worktree path constraints, `artelctl`, both ACP role launch commands and canonical isolated `home` directories, and (for `revmux`) binary/config/home/`path_dirs`/optional `agy_bin`/`reviews_root` safety. Both `projects readiness` and pre-launch execution (`acp.Run`) use the same non-executing command verifier in the role's actual launch `PATH` (`dirname(artelctl):/usr/local/bin:/usr/bin:/bin`) without modifying the owner's environment:
  - Supported forms: a direct absolute executable with its own arguments (for example `["/abs/agy", "acp", "--sandbox"]`), an absolute Node binary with a clean absolute readable regular script as its first argument (`["/abs/node", "/abs/adapter.mjs", ...]`; scripts passed to Node only require read permission, whereas executable commands, wrapper targets, `CODEX_PATH`, and interpreters require execute permission, and directly executed `#!` scripts require both read and execute permission), `/usr/bin/env` with simple `NAME=value` assignments (including `CODEX_PATH=/abs/cli` and clean non-empty absolute `PATH=...`) followed by an unambiguous absolute executable without `=` in the target path (for example `["/usr/bin/env", "CODEX_PATH=/abs/codex", "/abs/codex-acp"]`, `["/usr/bin/env", "NAME=value", "CODEX_PATH=/abs/cli", "/abs/node", "/abs/adapter.mjs"]`, or `["/usr/bin/env", "PATH=/opt/node/bin:/usr/bin:/bin", "/abs/adapter"]`), and directly executable adapters with supported first-line shebangs within Linux `BINPRM_BUF_SIZE` (256 bytes, non-nested binary interpreter: `#!/abs/interp` without a Node argument, `#!/usr/bin/env node`, or `#!/usr/bin/env -S NAME=value CODEX_PATH=/abs/cli node` using only ASCII space/tab word separators without quotes or substitutions).
  - For a bound project, common script interpreters (Python, PyPy, Ruby, Perl, Lua, PHP, Bun and shells such as sh or bash) require a clean absolute script path as the first argument, optionally following `--`. An implicit entrypoint, inline program or module flag cannot establish which file will run. Use a trusted external executable or an explicit script. The owner remains responsible for custom executables and their runtime imports.
  - A separate Git directory can hide the main checkout from `git worktree list`. Profile paths and intermediate symlink targets are also checked against Git directory pointers. An unresolved peer counts toward the capacity limit unless it can be ruled out for the particular repository. Research enqueue checks the bound checkout, Git common directory and object format again during the write transaction.
  - For bound profiles a direct interpreter shebang must leave the verified launcher as the entrypoint. A secondary script name, inline code or module selector is rejected. A nonempty argument requires a recognized interpreter and an explicitly supported option. Simple interpreter switches such as Python `-u` and shell `-e` are supported.
  - If a refresh cannot inspect a bound repository, the worker pool pauses new claims for that project. It retries only unavailable identities with bounded Git probes and exponential backoff from 500 ms to 30 s. Restoration requires a matching live repository, current durable binding and trusted catalog. Receipt replay and background recovery use the same bounded Git inspection policy. Active turns keep their existing slots. At startup, a catalog-verified binding awaiting Git inspection retains any configured pending reviews and cannot claim work before the check succeeds. Archiving a bound project with a matching reviewer pauses pending rounds across restart. Unarchiving makes the same round eligible after verification. Both ACP and revmux recheck registration and the durable binding after workspace preparation. The ACP prompt transaction rejects an assignment if its registered root has changed since the claim. Revmux checks daemon admission and the binding again before each subprocess. While the registered root differs from the binding, creating a request returns a conflict. Restore the root before retrying with the same key. Workers also check the registered root in the claim transaction. An incompatible root pauses assignments and pending review rounds, including across restart when the named reviewer still matches.
  - Unsupported or unsafe forms fail closed before spawn with sanitized `executable_*` / `launch_*` codes and guidance to configure an explicit absolute command: missing or unreadable scripts, missing or non-executable `CODEX_PATH` or wrapper targets, missing interpreters or fatal `PATH` lookup errors (such as symlink loops `ELOOP`) on the effective launch `PATH`, ambiguous `env` symlinks resolving to a differently named or multicall binary, GNU `env` flags, nested `env` chains, `=` in the `env`/`env -S` target position, direct `#!/abs/node <arg>` shebangs (including `nodejs` and aliases), non-ASCII whitespace (such as NBSP) or quoted/substituted/overlong (>255-byte) or nested `#!` shebangs, empty or relative `PATH=` overrides, Node pre-script flags (such as `-e` or `--require`), direct or intermediate `/proc` or `/dev/fd` magic links, non-UTF-8 canonical targets, and `env`/`env -S` overrides of protected runtime variables (`HOME`, `TMPDIR`, `ARTEL_*`, and `GIT_*` in research). For ordinary roles, `acp.Run` verifies the canonical target file before launch while preserving the configured direct invocation path for symlinked scripts.
- `unverified` explicitly lists `adapter_execution_not_run`, `adapter_auth_and_model_not_checked`, `live_session_not_checked`, `worktree_creation_not_executed` (plus `revmux_execution_not_run` when `revmux` applies). Local `ready=true` never proves adapter startup, ACP v1 protocol support, Node/runtime module resolution, provider sign-in, credentials, quotas, model availability, or a live session, and never triggers a paid model turn.
- Output never discloses credentials, config file contents, channel dialogue, binary/HOME/config_dir/`path_dirs` paths, command arguments, `model`/`level`, or `revmux` profile names; failures return static sanitized codes and messages.
- `delivery_boundary` states `scope: "local_verified_git_revision"`, `worktree_branch_prefix: "artel/request/"`, allowed local worktree commits/verification, and disallowed `git_push`, `remote_pull_request`, `publish`, `deploy`, and `network_delivery`.

Choose separate, private profile homes outside the checkout and daemon directories. The daemon starts the configured local commands **as its own OS user**. An assignment credential limits Artel API operations to its request and role. A same-UID program can still access that user's files, credentials and processes under normal OS permissions. Only enable trusted adapter executables, configuration and checkout contents. Use a dedicated OS account or VM when a separate host trust boundary is required.

The following example uses `jq` and the installed pilot executables on your PATH. Run the setup in **Shell 2** (which holds `ARTEL_TMP`, `ACP_CONFIG`, and `PROJECT`). Resolve and verify each executable path **before** generating `$ACP_CONFIG` so an empty `command -v` result cannot silently write a broken wrapper profile (`projects readiness` also rejects missing or non-executable wrapper targets, interpreters, and `CODEX_PATH`, missing or unreadable scripts passed to `node`, and directly executed `#!` scripts lacking read or execute permission before the first turn). Give the dedicated coordinator HOME a normal Codex CLI login and the developer HOME a normal agy login before starting workers. Run each login from a shell with `CODEX_HOME`, `XDG_CONFIG_HOME`, `XDG_DATA_HOME`, `XDG_STATE_HOME`, `XDG_CACHE_HOME` and `XDG_RUNTIME_DIR` unset. Set `HOME="$COORD_HOME"` for `codex login` and `HOME="$DEV_HOME"` for the vendor's interactive agy sign-in. Use each profile's normal on-disk credential store. The worker starts with a fresh environment containing its HOME, a limited PATH (the CLI directory and standard binary directories), and Artel assignment variables. Parent API keys and custom XDG variables are omitted. Ensure dependencies such as Node are available on that PATH.

```sh
# Shell 2 (uses ARTEL_TMP, ARTELCTL, ACP_CONFIG, and PROJECT)
umask 077
COORD_HOME="$ARTEL_TMP/coordinator-home"
DEV_HOME="$ARTEL_TMP/developer-home"
mkdir -m 700 "$COORD_HOME" "$DEV_HOME"
CODEX_ACP_BIN=$(command -v codex-acp) && \
  CODEX_BIN=$(command -v codex) && \
  AGY_BIN=$(command -v agy) && \
  test -x "$CODEX_ACP_BIN" && test -x "$CODEX_BIN" && test -x "$AGY_BIN" && \
  jq -n --arg project "$PROJECT" --arg cli "$ARTELCTL" \
    --arg adapter "$CODEX_ACP_BIN" --arg codex "$CODEX_BIN" \
    --arg agy "$AGY_BIN" --arg coord_home "$COORD_HOME" --arg dev_home "$DEV_HOME" \
    '{artelctl:$cli, turn_timeout_seconds:900, projects:{($project):{
      coordinator:{command:["/usr/bin/env",("CODEX_PATH="+$codex),$adapter], home:$coord_home,
        model:"gpt-6.2-astra", level:{id:"reasoning_effort", value:"high"}},
      developer:{command:[$agy,"acp","--sandbox","--disable-telemetry","--include-default-customizations=false"],
        home:$dev_home, model:"gemini-pro-orchestrator-neon", options:[{id:"mode",value:"auto"}]}
    }}}' > "$ACP_CONFIG"
```

For a local pilot config containing the former `codex_path` field, move that path into the command as `CODEX_PATH` using the example above and remove the old field.

Each project in `--acp-config` defaults to sequential execution (`max_concurrent_requests: 1` when omitted). To run independent requests concurrently inside one registered project (for example, `2` for the pilot) without registering a duplicate checkout, DB migration, or API changes, set optional `"max_concurrent_requests": 2` (integer `1..8`; explicit `null`, `0`, non-integers, or out-of-range values are rejected on daemon startup) inside `projects.<project-id>` and restart `arteld`:

```json
{
  "artelctl": "/path/to/artelctl",
  "turn_timeout_seconds": 900,
  "projects": {
    "<project-id>": {
      "max_concurrent_requests": 2,
      "coordinator": { "...": "..." },
      "developer": { "...": "..." }
    }
  }
}
```

The limit applies jointly to active ACP turns and running `revmux` rounds, enforcing both the project limit and the strictest active limit per pinned canonical root path regardless of claim order (re-registering or moving a root never sums capacity, archived registrations' active work still counts against that root, and independent roots remain unstarved). Each individual request and its worktree still runs at most one executor at a time (cards within one request are never parallelized, `revmux` waits until the coordinator turn finishes, and a no-longer-ready setup claim stays fenced until adapter and descendant cleanup completes). Once the asking turn finishes waiting for an owner decision—or on `setup_retry_backoff`—the slot is released for other ready requests, and distinct projects continue running in parallel.

The config must be an owner-owned 0600 regular file under a 0700 parent, with an absolute path free of symlinks. Supply absolute executable paths and existing canonical workspace and home paths. agy uses its advertised default level for Neon. Each adapter must confirm its configured `model`, any explicit `level`, and any explicit `options` (up to 16 distinct ACP `select` `configOptions`, such as `mode`) before a prompt; unadvertised values, silent model substitution, or reverted options fail closed before `session/prompt`. Configure the adapter's own noninteractive project permissions for local Git and workspace edits; for profiles that use the CLI transport (`artel_transport: "cli"` or `"auto"` without `--sandbox`) also allow reading the private assignment file and calling `artelctl` on loopback (profiles using `artel_transport: "mcp"`—including the default for sandboxed `agy`—instead use the scoped stdio MCP bridge described below, and `--sandbox` with explicit `cli` fails closed before dispatch). The ACP client cancels all interactive permission requests except the strictly scoped single-use `allow_once` for Artel's attached MCP tools described below. The daemon issues a private assignment file on each turn and gives the adapter its path and endpoint.

**agy в автономной работе.** При создании профиля координатора или разработчика
`artelctl init` сохраняет `--sandbox` и опцию ACP `mode=auto`. После выбора модели
и уровня Artel проверяет, что адаптер подтвердил режим. Если Auto недоступен,
ход остановится до передачи задания. В Auto сам agy разрешает безопасные команды
и правки в рабочей копии.

**Выбор транспорта Артели (`artel_transport`) и изоляция терминала.** Способ
доступа к операциям Артели отделён от изоляции терминала и задаётся владельцем в
доверенном профиле `--acp-config` полем `artel_transport` (`"auto"` по умолчанию,
`"mcp"` или `"cli"`). Модель не может менять транспорт или расширять права;
изменение `artel_transport` меняет `Profile.Key` (версию профиля).

- `"auto"` (или поле не задано): для профилей с `--sandbox` выбирается `"mcp"`
  (с проверкой идентификации адаптера `agy` в `initialize`, сохраняя совместимость
  с версионированными путями вроде `/opt/agy-1.6.4 acp --sandbox` без изменения
  версии закреплённого профиля), для остальных профилей — `"cli"`.
- `"mcp"`: `arteld` подключает ограниченный stdio MCP-мост
  `artelctl mcp --endpoint <URL> --agent-file <grant> --status-file <status>` в
  `session/new` и `session/load` (обновляя грант на каждом ходе и никогда в
  research-режиме), независимо от наличия `--sandbox` (в том числе внутри внешней
  изоляции `bwrap`). Мост принимает только привязанный к pinned TLS и активному
  `claim` грант (токен владельца и claimless-гранты отклоняются), фильтрует
  инструменты по роли, записывает безопасные счётчики жизненного цикла в
  `0600` `--status-file` без секретов и возвращает `outcome_unknown` с тем же
  `idempotency_key` при неоднозначном исходе мутации. Чужие карточки и устаревшие
  `claim` отклоняются сервером.
  - **Точечное `allow_once` для MCP-инструментов Артели:** на этапе
    `session/prompt` активной сессии (никогда при `session/new`/`session/load`,
    никогда в research-режиме и никогда для `allow_always`) ACP-клиент разрешает
    однократный `session/request_permission` (`kind="allow_once"`) **только** для
    подключённого сервера `"artel"` с именем инструмента из ролевого белого
    списка `artel_*` в одной из двух строго проверяемых форм: (1) прямой вызов
    `call_mcp_tool` (с проверкой согласованности `rawInput` и `args`), либо
    (2) корреляция по `toolCallId` с живым, однозначным `session/update`
    `tool_call` (Codex ACP 2.13.0), расходуемая однократно при выдаче
    `allow_once`. Любые неизвестные, shell-, дублирующиеся или сторонние запросы
    разрешений по-прежнему отменяются (fail-closed).
- `"cli"`: агент обращается к `arteld` напрямую через `artelctl` и файл гранта.
  Для профилей с `--sandbox` этот режим **неподдерживаем**: `projects attach`
  отклоняет привязку (`HTTP 409`, код выхода CLI `1`), `projects readiness` и
  `projects preflight` возвращают `HTTP 200` со структурированным отчётом
  `ready=false` (`sandbox_cli_transport_unsupported`,
  `artel_transport_check="unavailable"`, код выхода CLI `3`), а worker preflight
  блокирует ход до публикации гранта и запуска адаптера — без молчаливого
  переключения на MCP или ослабления песочницы.

**Состояние проверки транспорта и диагностика `no_handoff`.**
`artelctl projects readiness` (`checks.acp.<role>`) и
`artelctl projects preflight` (`executor[]`) показывают `sandboxed` /
`sandbox_isolated`, выбранный `artel_transport`, `artel_transport_source`
(`"default"` | `"explicit"`) и состояние проверки `artel_transport_check`:
- `"ready"` — статически доступный хостовый `artelctl` для неизолированного CLI
  (не заменяет живую проверку хода);
- `"not_checked"` — транспорт `"mcp"` (статическая проверка хоста не запускает
  адаптер и не подтверждает работу MCP внутри хода; для `--sandbox` в `unverified`
  явно добавляется `sandbox_artel_access_not_checked`);
- `"unavailable"` — несовместимая конфигурация (например, `--sandbox` + `"cli"`).

Если ход завершился без передачи (`no_handoff`), сообщение блокировки в канале
содержит только безопасные категории, этап, транспорт, `adapter@version` и
числовые счётчики (без аргументов команд, токенов, путей файлов, текста поручений
или переписки):
- `category=permission_denied_connect, stage=connect` — запрос разрешения отменён
  на этапе подключения сессии;
- `category=mcp_not_connected, stage=connect` — MCP-мост не запустился/не прошёл
  `initialize` (либо не записал `--status-file` при нуле обращений к API и без
  наблюдаемого отказа разрешений);
- `category=permission_denied_tool, stage=prompt` (`scope=artel_mcp_tool | unknown_or_non_artel_tool | mixed_artel_and_non_artel`) — отменён запрос разрешения на инструмент или адаптер сообщил об отказе;
- `category=cli_unavailable, stage=prompt` — профиль с `--sandbox` без MCP-моста
  не сделал ни одного аутентифицированного вызова к `arteld`;
- `category=no_api_call, stage=prompt` — MCP-мост инициализировался (или профиль без
  `--sandbox`), но `arteld` не зафиксировал ни одного вызова API;
- `category=api_error, stage=prompt` — `arteld` отклонил один или несколько
  аутентифицированных вызовов API в этом ходе.

При блокировке не повторяйте ход с неизменными условиями: сначала проверьте
категорию в канале, состояние карточки (`artelctl requests transitions`,
`artelctl requests card`) и рабочее дерево. Устраните причину в окружении,
авторизации или внешней изоляции и затем возобновите исполнителя адресным
`artelctl requests message`. Для закреплённого именованного профиля не меняйте
его на месте (это вызовет `acp_binding_profile_version_mismatch`, а повторный
`projects attach` для уже привязанного проекта возвращает `HTTP 409`); для
inline-профиля в `projects.<id>` можно обновить `--acp-config` и перезапустить
`arteld` перед отправкой `requests message`.

**Матрица проверенных вариантов для `agy` 1.6.4 (`gemini-4-neon`, `thought_level=high`, `mode=auto`):**

| Вариант | Конфигурация | `readiness` / `preflight` | Фактический результат (изолированный стенд) | Минимальные условия и восстановление |
| --- | --- | --- | --- | --- |
| **1. Рекомендуемый** | `agy acp --sandbox`, `artel_transport: "mcp"` (или `"auto"`) | `ready=true`, `sandboxed=true`, `artel_transport="mcp"`, `artel_transport_check="not_checked"` | **Работает** в `session/new` и в `session/load` при доработке после `rework` с обновлённым грантом: `artel_card → development → коммит → artel_message → review / resubmit`, без дубликатов переходов (восстановление ранее заблокированной старой сессии после обновления версии требует явного `requests message` и не проверялось отдельно как live-сценарий) | `agy >= 1.6.4`, `mode=auto`, валидная авторизация в отдельном `HOME`, точечное `allow_once` в `arteld`. После сбоя — устранить причину в авторизации/окружении (или inline `--acp-config`) и отправить `requests message`. |
| **2. Неподдерживаемый** | `agy acp --sandbox`, `artel_transport: "cli"` | `projects attach`: `HTTP 409` / `exit 1`; `readiness` и `preflight`: `HTTP 200` (`ready=false`, `sandbox_cli_transport_unsupported`, `artel_transport_check="unavailable"`) / `exit 3` | Блокируется до выдачи работы (включая runtime preflight для inline-профилей): встроенный `--sandbox` изолирует shell-команды от хостового `artelctl`, файла гранта и loopback `arteld` | Переключить профиль на `artel_transport: "mcp"` или перенести запуск во внешнюю изоляцию (вариант 3). Не отключать `--sandbox` на рабочем хосте. |
| **3A. Внешняя изоляция + MCP** | `agy acp` без `--sandbox` внутри `bwrap` (`--ro-bind / /`, `--tmpfs /home`, `--tmpfs /tmp`), `artel_transport: "mcp"` | `ready=true`, `sandboxed=false`, `artel_transport="mcp"`, `artel_transport_check="not_checked"` | **Работает** (`session/new`: `artel_card → development → коммит → artel_message → review → accept`), подтверждая независимость MCP от `--sandbox` | Только во внешней изоляции (не на голом хосте!). Примонтировать отдельный `HOME`, каталог worktrees, `.git` репозитория, каталог грантов `artel-acp-<hash>` и read-only `artelctl`, сохранить доступ к loopback `arteld` и API модели. |
| **3B. Внешняя изоляция + CLI** | `agy acp` без `--sandbox` внутри `bwrap`, `artel_transport: "cli"` | `ready=true`, `sandboxed=false`, `artel_transport="cli"`, `artel_transport_check="ready"` | **Частично / зависит от политики разрешений адаптера:** вызовы `artelctl` доходят до `arteld` (`api_calls>0`), но при эскалации shell-команды в `mode=auto` Artel отменяет неизвестный permission request (`category=permission_denied_tool, scope=unknown_or_non_artel_tool`) | Требует внешней изоляции + явных неинтерактивных правил разрешений адаптера для нужных команд в рабочей копии; для `agy` предпочтителен вариант 1 или 3A (`mcp`). |

Чтобы проверить профиль целиком, запустите отдельную тестовую заявку на временном
репозитории и подтвердите по `artelctl requests transitions`,
`artelctl requests channel` и `git show <SHA>` переходы
`planned → development → review`, адресное сообщение координатору и
зафиксированный коммит.

**Ролевой stdio MCP для `codex-acp` (`@agentclientprotocol/codex-acp` 2.13.0) и точная диагностика `no_handoff`:**
Для координатора на `codex-acp` 2.13.0 явный `artel_transport: "mcp"` подключает
ограниченный `artelctl mcp` в `session/new` и в продолженных сессиях `session/load`
без расширения прав: `allow_once` выдаётся строго на живые вызовы `artel_*` из
ролевого списка `c.mcpAllowedTools` (с корреляцией `toolCallId` из `tool_call`
`rawInput: {server, tool}`), никогда на shell-команды, чужие MCP-серверы,
инструменты чужой роли (например `artel_close` для разработчика) или повторы из
истории `session/load`. При остановке `no_handoff` privacy-safe диагностика
различает отсутствие вызова (`no_api_call`), сбой инструмента/канала
(`channel_error`), отмену разрешения в Artel (`permission_denied_tool`) и
внутренний таймаут/отказ проверки адаптера (`reason=permission_wait_timeout` /
`reason=adapter_permission_denied`, явно без трактовки как отказ человека и без
недоказанных утверждений о конкретной отклонённой команде).

**Уже привязанный профиль.** Не меняйте содержимое закреплённого профиля в
`acp.json` — это изменит его версию. Для одной заявки со старым профилем
добавьте при ручном запуске обновлённого `arteld` параметр
`--agy-auto-request <UUID заявки>` к прежним аргументам с `--acp-config`.
Скопируйте UUID из `requests show` в нижнем регистре с дефисами.
Он действует на обе роли этой заявки только для прямого запуска
`agy acp --sandbox --disable-telemetry --include-default-customizations=false`
без заданных `options` и с уровнем `thought_level` либо без уровня.
Для таких ходов Artel каждый раз открывает отдельную сессию. История заявки
и рабочее дерево сохраняются. Параметр не меняет каталог, режим исследований
или другие заявки. Чтобы продолжить заблокированную карточку, сначала проверьте
её состояние и изменения, затем отправьте исполнителю `requests message`.


#### Attach projects live without restarting `arteld`

Instead of editing `projects.<project-id>` and restarting `arteld` for each new repository, you can start `arteld` with a private `0600` `--acp-config` containing a trusted named-profile catalog (`profiles`, plus optional `review_profiles`, `research_profiles`, and `delivery_check_profiles`) and zero static `projects` entries (static `projects` entries remain supported alongside durable bindings, and running `arteld` without `--acp-config` preserves manual mode):

```json
{
  "artelctl": "/path/to/artelctl",
  "turn_timeout_seconds": 900,
  "profiles": {
    "codex-coordinator": {
      "command": ["/usr/bin/env", "CODEX_PATH=/abs/codex", "/abs/codex-acp"],
      "home": "/srv/artel/coordinator-home",
      "model": "gpt-6.2-astra",
      "level": {"id": "reasoning_effort", "value": "high"}
    },
    "agy-developer": {
      "command": ["/abs/agy", "acp", "--sandbox", "--disable-telemetry", "--include-default-customizations=false"],
      "home": "/srv/artel/developer-home",
      "model": "gemini-pro-orchestrator-neon",
      "options": [{"id":"mode","value":"auto"}]
    }
  }
}
```

Use the owner-only `artelctl projects profiles` and `artelctl projects attach` commands to inspect available profiles and attach the first or any subsequent project live without restarting `arteld` or interrupting active turns on other projects:

```sh
# 1. Inspect privacy-safe named profile metadata (names, canonical SHA-256 versions, modes/defaults;
#    never commands, executable paths, private HOMEs, arguments, or secrets).
"$ARTELCTL" projects profiles --json --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN"

# 2. Atomically register and bind a new project (or replace --name with --project "$PROJECT" for an existing unbound project).
HEAD_SHA=$(git -C "$REPO" rev-parse HEAD)
"$ARTELCTL" projects attach --json \
  --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN" \
  --name "ACP pilot" --root "$REPO" --expected-head "$HEAD_SHA" \
  --coordinator codex-coordinator --developer agy-developer \
  --max-concurrent 1
```

Optional attach flags include `--project <UUID>` (mutually exclusive with `--name`/`--description`), `--review-mode coordinator|revmux`, `--review <NAME>` (required when `review_mode` is `revmux`), `--research <NAME>`, `--delivery-checks <NAME>`, `*-version <64-hex-sha256>` digests for any selected profile, `--expected-repo-common-dir`, `--expected-object-format sha1|sha256`, and `--request-id <UUID>` for safe idempotent replay after a lost response or HTTP `5xx`.

Current boundaries and limitations:
- **Owner-only and non-executing pre-write checks:** agent grants are rejected (HTTP `401`); commands, paths, or permissions cannot be injected from a repository or API payload. Before writing to SQLite, `arteld` verifies the canonical root, Git repository identity (`repo_common_dir`, `object_format`), committed `HEAD`, and a unified multi-root repository boundary set (canonical root, Git common directory, main checkout, and all linked worktrees, including configured/resolved paths and symlink hops) across daemon/worktree/reviews/grant paths, ordinary role `HOME`s, planning skill files, launch dependencies (`VerifyRoleLaunch`), `revmux` review paths (`binary`, `config_dir`, `home`, `path_dirs`, `agy_bin`, `reviews` root), `native` research (`HOME`, `policy_file`, and `ValidateResearchLaunch` with `BlockedLaunchPaths` separate from research `DeniedPaths`), delivery checks (`resolveVerifiedCheckExecutable`), and—when `--research` is explicitly selected—host Linux research supervision. `projects readiness` and final pre-grant/pre-launch checks re-verify the live worktree boundary set directly before issuing credentials or launching roles, `revmux` (passing live boundary roots in `ProtectedRoots`), `native` research, or delivery checks; statically configured legacy `--acp-config` role-binary contracts remain unchanged. After SQLite commit, `attach` confirms the exact binding is active in the published runtime snapshot and returns a retryable HTTP `503` (preserving the idempotency receipt for `--request-id` retry) instead of a false `201` if the checkout disappears or changes before activation.
- **Fail-closed bindings and isolation:** SQLite persists only versioned profile references and Git identity (no commands or secrets). On restart or pre-dispatch, a missing or modified catalog profile or changed Git repository identity fails closed for that project without silent substitution and without stopping healthy neighbors.
- **Live durable binding updates (`artelctl projects update-binding`):** already-bound projects cannot be rebound via `attach`, but owners can atomically update their durable ACP binding (for example adding `--review` + `--review-mode revmux`, adding or clearing `--delivery-checks`, switching `--developer`/`--coordinator`, or adjusting `--max-concurrent`) live without restarting `arteld` using `PATCH /v1/projects/{id}/binding` (`artelctl projects update-binding --project "$PROJECT" --expected-binding-version "$BINDING_VER" ...`, reading `binding_version` from `GET /v1/projects/{id}/readiness`). Both `attach` (for an existing unbound project) and `update-binding` fail closed (`HTTP 409`) whenever any autonomous work is open on the project (open requests, pending/active assignments, reviews, acceptance check runs, tech-ops, candidate commit intents, smoke runs, active merge train items, or background operations); finished `done`/`closed_external`/`rejected` history is permitted and is never woken. Static `--acp-config` `projects.<id>` entries remain immutable at runtime.
- **Shared limits and optional research profile:** per-project and shared-Git-database concurrency limits (including linked worktrees) apply jointly across ACP turns, `revmux` reviews, and background operations. Research supervision is checked when `--research` is configured for the preserved `native` research executor (ordinary requests never auto-invoke research); failure of optional research configuration does not block ordinary ACP requests on the project.
- **Live project updates:** `POST /v1/projects`, `PATCH /v1/projects/{id}` (when changing `root_path` or `archived`), and `PATCH /v1/projects/{id}/binding` refresh the running daemon's immutable runtime snapshot without restart or global `RecoverACP`. (`PATCH /v1/projects/{id}` edits of `review_mode` or `acceptance_checks` alone are serialized under the delivery-policy lock and read directly from SQLite.)
- **Guided CLI setup (`artelctl init`) and unified entry (`artel`):** `artelctl init` wraps read-only environment inspection, offline private config preparation, and live attachment (`POST /v1/projects/attach` + `GET /v1/projects/{id}/readiness`) without starting or restarting `arteld`. When the running `arteld` catalog contains a `review_profiles` entry, both live `artelctl init` and `artel run` default new projects to mandatory `review_mode: "revmux"` (auto-selecting a single review profile, requiring `--review NAME` or explicit `--review-mode coordinator` when multiple exist); `--delivery-checks NAME` stays explicit opt-in. Multiple projects share one daemon queue through `artel run`, `artelctl requests create`, and the shared Kanban board (`artel` / `arteltui`).
- **Unified `artel` CLI facade (`cmd/artel`):** running `artel` with no arguments opens the embedded Kanban TUI; `artel run [--team] [--review-mode revmux|coordinator] [--review NAME] [--delivery-checks NAME] "goal"` submits `direct` (default) or `coordinator` (`--team`) tasks, offers one-time `attach` for new repos with mandatory `revmux` by default when available, warns before `create` if an already-bound project lacks mandatory `revmux` (printing the exact `artelctl projects update-binding` command), and fails closed (`0 POST`) on conflicting attach flags for already-bound projects. `artel status [--all] [--closed recent|all]` displays project boards with stop-reason diagnostics (`↳ ...`, distinguishing stopped `tech-ops`, review/acceptance blocks, open questions, plan approval, unambiguous ACP executor blocks, and ambiguous blocks with `0 POST`), `artel diff N [--chain] [--json]` prints read-only unified diffs, `artel accept N` verifies the local checkout read-only and prints the exact SHA merge command, `artel rework N "goal"` creates a follow-up from `done` requests (`0 POST` on open tasks), and `artel retry N --agent PROFILE` switches the executor explicitly.

#### Guided setup and attachment with `artelctl init`

`artelctl init` provides a single non-executing onboarding entrypoint for both humans (readable text output) and automation (`--json` without interactive prompts), paired with the portable operator skill in [skills/artel/SKILL.md](../skills/artel/SKILL.md). Published release `v0.1.0` does not include `artelctl init`; use a compatible build or release containing `init`.

1. **Read-only preview (default, zero side effects):**
   ```sh
   "$ARTELCTL" init --json --root "$REPO" \
     --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN" --data-dir "$ARTEL_DATA"
   ```
   Preview writes no files, starts or restarts no daemon, creates no trial projects/requests/worktrees, and executes zero adapters, models, `research`, or `revmux`. It reports installed Artel binaries, canonical Git root / `HEAD` / object format / worktree and separate-`.git` repository boundaries, available Codex (`codex` + `codex-acp`), Claude Code (`claude-agent-acp`), agy, and Pi (`openma-pi-acp`) adapters verified via `VerifyRoleLaunchWithBlockedPaths`, missing dependencies, `ProbeResearchMode` / `ValidateResearchLaunch` support (native adapter sandboxes by default where supported; optional native research with Linux process supervision), recommended mixed or single-agent isolated-session team, and explicit `limitations` / `unverified` items (provider sign-in, credentials, quotas, and model availability are never checked or guessed).

2. **Offline private preparation (`--apply` without a running `arteld`):**
   ```sh
   "$ARTELCTL" init --json --apply --root "$REPO" \
     --data-dir "$ARTEL_DATA" --token-file "$ARTEL_TOKEN" --acp-config "$ACP_CONFIG" \
     --coordinator codex --coordinator-model <EXACT_MODEL_ID> \
     --developer agy --developer-model <EXACT_MODEL_ID>
   ```
   Requires explicit model IDs for new profiles (never guessed) and refuses live-attach flags (`--approve-attach`, `--request-id`), invalid/unsafe existing config, policy conflicts, or paths overlapping repository worktrees or daemon state. It validates the staged candidate with `acp.ReadConfig` before writing private `0700` role `HOME`s and `0600` `acp.json`, preserves existing profiles/projects, and prints `status: "prepared"`, manual login steps (when the selected CLI and interpreter are verified on a safe `PATH`), the manual `arteld` start command via `/usr/bin/env PATH=...` when both `/usr/bin/env` and a trusted `arteld` outside repository/daemon boundaries are verified (otherwise omitting the manual start command and explaining why in `next_steps`/`limitations`), and the follow-up attach/preview command. It never auto-starts `arteld`. Offline `--project` without `--root` leaves the checkout unresolved until live preview. Pass the registered checkout explicitly to generate a repository-specific research policy.

3. **Live attachment to a running verified `arteld` (`--apply --approve-attach`):**
   ```sh
   "$ARTELCTL" init --json --apply --approve-attach --root "$REPO" \
     --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN" --data-dir "$ARTEL_DATA" \
     --expected-head "$HEAD_SHA" \
     --expected-repo-common-dir "$REPO_COMMON_DIR" \
     --expected-object-format "$OBJECT_FORMAT" \
     --request-id "$ATTACH_UUID" \
     --coordinator codex-coordinator --developer agy-developer
   ```
   Reuses the running daemon without restart, requires explicit `--approve-attach`, pins verified Git identity (`--expected-head`, `--expected-repo-common-dir`, `--expected-object-format`) and catalog profile versions, and confirms readiness via `GET /v1/projects/{id}/readiness` (separate from provider login/model checks). On a lost response or HTTP `5xx`, add `--replay-only` to the approved command with the original `--request-id`, `--expected-head`, `--expected-repo-common-dir`, `--expected-object-format`, and project selector (`--name`/new-project flags vs `--project <UUID>`). Repeating `init` on an already-configured project reports `status: "already_configured"` without duplicating registrations or weakening `review_mode`.

   With an explicit UUID the CLI first reads owner-only `GET /v1/projects/attach` using the same `Idempotency-Key`. A new UUID goes through the same preflight as an automatically generated UUID. All existing-project submissions pin `expected_project_version`, even with an explicit root. Each invocation uses the verified connection to one database throughout. A new invocation can discover another database. For recovery always use `--apply --approve-attach --replay-only --request-id "$ATTACH_UUID"` together with the original arguments. Without a matching receipt, recovery exits 1 and makes no attachment. Verify the original daemon and reconcile its state before considering a fresh submission. A saved receipt restores the original Git and profile defaults. The CLI then calls `POST /v1/projects/attach?replay_only=true`, which verifies the complete request hash and active binding and cannot create a new binding. A historical receipt alone does not establish readiness. A missing subdirectory can only recover the original root on this read-only path. Use matching CLI and daemon versions for this protocol.

   Exit codes:
   - **Preview (without `--apply`):** `0` when the report is rendered (callers must inspect `blockers` and `missing_inputs` in the output), `2` on invalid CLI flags.
   - **Apply (`--apply`):** `0` (prepared, or attached/configured and ready), `1` (blocker, policy conflict, discovery/auth/API error), `2` (invalid CLI flags, missing input, or missing `--approve-attach`), `3` (live project attached/configured with `readiness.ready=false`, full report on stdout and empty stderr).

#### Pi as a coordinator or developer

Either role accepts the same profile shape. The scheduler, assignment credentials, request channel, recovery and model negotiation apply to every adapter. To use Pi, replace the chosen role in the config with a profile like this, substituting the absolute installation paths, private HOME and model ID from that Pi installation.

```json
{
  "command": ["/opt/artel/pi/node_modules/.bin/openma-pi-acp", "--pi-package-dir", "/opt/artel/pi/node_modules/@earendil-works/pi-coding-agent", "--no-delegation"],
  "home": "/srv/artel/pi-home",
  "model": "provider/model-id"
}
```

Install the tested pair in an adapter directory with `npm install --prefix /opt/artel/pi --ignore-scripts @openma/pi-acp@0.1.9 @earendil-works/pi-coding-agent@1.5.2`, choosing a writable path (also verified with `@openma/pi-acp@0.1.9`, `@earendil-works/pi-coding-agent@1.12.0`, Node `26.13.1`, `openai-codex/gpt-6.3-astra`, `level: {"id": "thinking", "value": "high"}`). Configure the provider under the dedicated HOME. Pi advertises model values as `provider/model-id` and uses `thinking` for the optional reasoning level on supported models. This ACP path works without the observer extension or an interactive Pi session. [Pi ACP adapter](https://github.com/openma-ai/pi-acp).

**Прокси и чистое окружение для `@openma/pi-acp` (диагностика `rpc_error` с HTML).**
Обычный `pi` CLI (`@earendil-works/pi-coding-agent@1.12.0`) при старте вызывает `applyHttpProxySettings(settings.httpProxy)` и `configureHttpDispatcher` (`undici.EnvHttpProxyAgent`), тогда как `@openma/pi-acp@0.1.9` запускает `createAgentSession` напрямую через SDK без настройки `undici`, а встроенный `fetch` в Node.js (`v24`/`v26`) игнорирует `HTTP_PROXY`/`HTTPS_PROXY` без флага `NODE_USE_ENV_PROXY=1`. В результате в среде, где провайдер модели доступен только через прокси, `session/new` проходит, но `session/prompt` идёт в обход прокси и может вернуть JSON-RPC `-32000` с HTML-страницей (например, «Unable to load site»).

`arteld` намеренно не наследует произвольные переменные родительской оболочки и не отключает TLS. Если доступ к провайдеру требует прокси, передайте `NODE_USE_ENV_PROXY=1`, `HTTP_PROXY`, `HTTPS_PROXY` и `NO_PROXY=localhost,127.0.0.1,::1` **явно** в доверенной команде профиля через `/usr/bin/env`, и используйте отдельный чистый `--agent-dir` (только с нужной авторизацией и без автоустанавливаемых npm `packages` в `settings.json`, которые могут писать в `stdout` и нарушать JSON-RPC):

```json
{
  "command": [
    "/usr/bin/env",
    "NODE_USE_ENV_PROXY=1",
    "HTTP_PROXY=http://127.0.0.1:2080",
    "HTTPS_PROXY=http://127.0.0.1:2080",
    "NO_PROXY=localhost,127.0.0.1,::1",
    "/usr/bin/node",
    "/opt/artel/pi/node_modules/@openma/pi-acp/dist/bin.js",
    "--agent-dir", "/srv/artel/pi-agent",
    "--session-dir", "/srv/artel/pi-sessions",
    "--pi-package-dir", "/opt/artel/pi/node_modules/@earendil-works/pi-coding-agent",
    "--no-delegation",
    "--model", "openai-codex/gpt-6.3-astra:high",
    "--quiet-startup"
  ],
  "home": "/srv/artel/pi-home",
  "model": "openai-codex/gpt-6.3-astra",
  "level": {"id": "thinking", "value": "high"}
}
```

**Диагностика `rpc_error`, отсутствие слепых повторов и живой smoke-тест.**
`artelctl projects readiness` проверяет только локальные файлы/пути и никогда не делает платных запросов к модели (`live_session_not_checked` и `adapter_auth_and_model_not_checked` в `unverified`). Для подтверждения работоспособности модели выполните отдельный явный smoke-тест во временном репозитории (проверяя реальный `session/new`, `session/load` и проход карточки `planned → development → review`).

Поведение при JSON-RPC ошибках зависит от этапа:
- **Отказ `session/load`** штатно сбрасывает прежнюю диагностику RPC и переходит к `session/new` в том же процессе до отправки задания (`load_fallback=true`); если `session/new` и `session/prompt` успешны, назначение не блокируется.
- **Терминальный отказ настройки (`initialize`, `session_new`, `session_config`)** завершается до отправки `session/prompt` со своей причиной настройки и безопасным хвостом `(stage=..., adapter=..., rpc_code=..., category=...)`, без слепого повтора.
- **Ошибка RPC в фазе `running` (`session_prompt`)** переводит назначение в `blocked` с `turn outcome unknown` без слепых повторов и записывает в канал только безопасные поля: этап (`stage=session_prompt`), адаптер и версию (`adapter=pi@0.1.9`), числовой код RPC (или `rpc_code=unknown`, если код отсутствует) и категорию (`category=unexpected_html_response` при HTML-документе в ответе ошибки, иначе явно `category=unknown`) — без сырого тела RPC, HTML, URL с параметрами, заголовков, токенов, переменных окружения и текста заданий. При уже подтверждённой финальной передаче (`handed_off=2`) поздняя ошибка RPC не теряет принятый результат.

После сбоя `turn outcome unknown` сначала проверьте рабочее дерево, карточку и канал. Если причина внешняя (прокси/авторизация/сеть) и профиль не меняется — устраните её и возобновите работу явным `artelctl requests message`. Для inline-профиля `projects.<id>` можно обновить `command` в `--acp-config` и перезапустить `arteld` перед отправкой `requests message`. Для закреплённого именованного профиля (`projects attach`) не редактируйте `command` на месте (это меняет версию профиля и вызывает `acp_binding_profile_version_mismatch`, а повторный `projects attach` для уже привязанного проекта возвращает `HTTP 409`) — для новой команды требуется отдельная привязка/проект.

#### Claude Code (`claude-agent-acp`) as a coordinator or developer

Claude Code uses the exact same core ACP scheduler, worktree isolation, claim-scoped assignment credentials, request channel, recovery, `revmux`/coordinator review, and metrics path as Codex, agy, and Pi—there is no separate Claude execution path, hardcoded model, or automatic package installation.

**Prerequisites:**
- Install the ACP adapter [`claude-agent-acp`](https://github.com/agentclientprotocol/claude-agent-acp) (`@agentclientprotocol/claude-agent-acp`) separately into a trusted directory outside the repository and daemon data directory (for example, `npm install --prefix /opt/artel/claude-acp --ignore-scripts @agentclientprotocol/claude-agent-acp`). **A plain `claude` CLI executable alone does not prove ACP support**; pointing a profile at a non-ACP `claude` binary fails closed before `session/prompt` (`invalid or interrupted ACP exchange`) without leaking stdout/stderr, and a bare `agentInfo.name: "claude"` is not classified as `adapter: "claude"`.
- Ensure Node (and any runtime executable required by your adapter installation) is available on `arteld`'s stripped worker `PATH` (`dirname(artelctl):/usr/local/bin:/usr/bin:/bin`), or invoke it explicitly via `/usr/bin/env PATH=... /path/to/claude-agent-acp` or `["/abs/path/to/node", "/abs/path/to/claude-agent-acp/dist/index.js"]`.
- Prepare a dedicated private profile `HOME` directory (mode `0700`, outside the checkout and daemon data dir) and set its canonical absolute path as the profile's `"home"` field (for example `/srv/artel/claude-home`). Sign in with `HOME` set to that profile `home` directory (leaving your personal `~/.claude` untouched), and configure noninteractive permissions under `<profile-home>/.claude/settings.json` (and/or via the optional ACP `options` entry below) for local Git, worktree edits, reading the assignment file, and calling `artelctl` on loopback, because Artel's ACP client cancels all interactive `session/request_permission` prompts except the strictly scoped `allow_once` for Artel's attached MCP tools when `artel_transport: "mcp"` is active.

**Role profile example** (replace the chosen `coordinator` or `developer` role in `projects.<project-id>`, substituting your absolute adapter path, private `HOME`, and an exact `model` / optional `level` / optional `options` advertised by your installed `claude-agent-acp` version):

```json
{
  "command": ["/opt/artel/claude-acp/node_modules/.bin/claude-agent-acp"],
  "home": "/srv/artel/claude-home",
  "model": "claude-opus-4-6[1m]",
  "level": {"id": "thought_level", "value": "high"},
  "options": [
    {"id": "mode", "value": "dontAsk"}
  ]
}
```

- `model` is required and must match a value advertised by `claude-agent-acp` (for example `sonnet`, `opus`, `sonnet[1m]`, `claude-opus-4-6[1m]`, etc.); Artel calls `session/set_config_option` and rejects silent substitution or unadvertised models before `session/prompt`.
- `level` (for example `{"id": "thought_level", "value": "high"}`) and `options` (for example `{"id": "mode", "value": "dontAsk"}` or `"acceptEdits"`) are optional; omit any option your selected model or adapter version does not advertise. Every configured option is verified against the adapter's current `configOptions` after `model` selection, and every prior option (including `model`) is re-verified after each `session/set_config_option`.

**Readiness check and mixed-role verification (two permutations):**
1. **Run `artelctl projects readiness --project "$PROJECT"`** after restarting `arteld` with `--acp-config "$ACP_CONFIG"`. Missing or non-executable commands, unreadable scripts, non-executable `CODEX_PATH` CLIs, missing `PATH` interpreters (including behind `/usr/bin/env`, `node`, or supported shebangs), or unsupported wrapper forms fail immediately with exit `3` (`ready: false`, sanitized `executable_*` / `launch_*` codes) without leaking paths, arguments, or assignment values. Even when `ready: true` (exit `0`), `unverified` explicitly reminds you that adapter launch, ACP v1 handshake, runtime modules, authentication, quotas, and advertised model/options are **not** executed by readiness—and static launch verification does not prove that a binary speaks ACP.
2. **Mixed run 1 (Claude coordinator + another developer):** place the `claude-agent-acp` profile under `projects.<project-id>.coordinator` and a Codex, agy, or Pi profile under `developer` (the project's `review_mode`—`"coordinator"` or `"revmux"`—is set when registering the project with `artelctl projects register --review-mode` or updated via `PATCH /v1/projects/{id}`, not as a field in `--acp-config`; when `review_mode` is `"revmux"`, also include the `projects.<project-id>.review` block in `--acp-config`), confirm `projects readiness` exits `0`, create a scoped local request, and verify the channel handoff, verified local Git revision, review outcome, and filtered metrics:
   ```sh
   "$ARTELCTL" stats agents --project "$PROJECT" --adapter claude \
     --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN"
   ```
3. **Mixed run 2 (another coordinator + Claude developer):** swap the roles (`coordinator` = Codex/agy/Pi, `developer` = `claude-agent-acp`), restart `arteld`, re-check `projects readiness`, submit a second request, and confirm channel exchange, revision submission/review, and `stats agents --project "$PROJECT" --adapter claude --role developer`. Confirmed `claude-agent-acp` `agentInfo` identifiers record `adapter: "claude"`, persist observed tokens and USD cost when reported, and leave unreported counters as explicit `null` with `missing_turns` coverage without guessing.

**Verification boundary (isolated fixtures vs. live pilot):** automated tests (`go test ./internal/acp/... ./internal/app/...`) verify capability negotiation, optional `level`+`options`, `[1m]` model IDs, non-ACP plain `claude` / missing binary / unsupported parameter diagnostics before `prompt`, claim-scoped HTTP `401` enforcement, both mixed-role permutations with request channel and `revmux`/coordinator review, and `stats agents --adapter claude` strictly on **isolated deterministic Python fixtures** without running real Claude, touching user accounts, installing packages, or accessing the network. Live verification against an owner-installed `claude-agent-acp` binary and real credentials (actual advertised `model`/`thought_level`/`mode` values, noninteractive permission settings, and live usage/cost reporting) is performed separately by the owner.

After the profile logins—and, if you selected `REVIEW_MODE=revmux`, after adding the `review` block and provisioning its profiles from [Enable mandatory revmux review (Artel pilot)](#enable-mandatory-revmux-review-artel-pilot)—stop the bootstrap daemon in **Shell 1** with Ctrl+C, derive `ACP_CONFIG` from Shell 1's own `ARTEL_TMP`, and restart `arteld` with the same private data directory, owner token, and `--acp-config`:

```sh
# Shell 1 (same ARTEL_TMP, ARTEL_DATA, ARTEL_TOKEN as initial startup)
export ACP_CONFIG="$ARTEL_TMP/private/acp.json"
"$ARTELD" --data-dir "$ARTEL_DATA" --token-file "$ARTEL_TOKEN" \
  --listen 127.0.0.1:0 --acp-config "$ACP_CONFIG"
```

In **Shell 2**, update `ARTEL_ENDPOINT` to the **new** ephemeral port printed by Shell 1, confirm `projects readiness` exits `0` (`ready=true`), and—when `REVIEW_MODE=revmux`—also assert `configured.review_required_for_new_requests == true` and `checks.review.status == "pass"` before creating the first authorized request. Capture `readiness` stdout into a variable before piping to `jq` so exit code `3` (or `1`/`2`) is never masked by `jq` and always stops before `requests create` even without `set -o pipefail`:

```sh
# Shell 2 (update ARTEL_ENDPOINT to the restarted daemon's new port)
export ARTEL_ENDPOINT="http://127.0.0.1:<NEW_PORT>"
READINESS=$("$ARTELCTL" projects readiness \
  --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN" --project "$PROJECT") && \
  printf '%s\n' "$READINESS" | jq '{ready, configured, checks, unverified, delivery_boundary}' && \
  { [ "$REVIEW_MODE" != "revmux" ] || printf '%s\n' "$READINESS" | jq -e '.configured.review_required_for_new_requests == true and .checks.review.status == "pass"' >/dev/null; } && \
  CREATE_JSON=$("$ARTELCTL" requests create \
    --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN" \
    --project "$PROJECT" --goal 'Add a local greeting and verify its output') && \
  REQUEST=$(printf '%s\n' "$CREATE_JSON" | jq -r .id)
```

#### Enable mandatory revmux review (Artel pilot)

Projects default to `review_mode: "coordinator"`, where the coordinator's scenario verification and `close` complete the request without an external review. To require independent `revmux` review before request closure (as required for the Artel pilot):

1. For a **new** project, select `REVIEW_MODE=revmux` during the single `artelctl projects register` call in [Register the project and prepare profiles](#register-the-project-and-prepare-profiles) (do not register the same `$REPO` path a second time), then confirm `"review_mode":"revmux"` via `artelctl projects list --root "$REPO"`:

```sh
LIST_JSON=$("$ARTELCTL" projects list \
  --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN" --root "$REPO") && \
  printf '%s\n' "$LIST_JSON" | jq .
```

For projects attached through a named ACP binding, both `artel run` and live `artelctl init` default new projects to `review_mode: "revmux"` automatically when the daemon catalog includes a `review_profiles` entry (use `--review-mode coordinator` to opt out explicitly). On an already-bound project currently in `coordinator` mode without a review profile, upgrade both the binding and review mode atomically in one call via `artelctl projects update-binding --project "$PROJECT" --expected-binding-version "$BINDING_VER" --review "$REVIEW_PROFILE" --review-mode revmux --expected-project-version "$PROJECT_VER"` once no autonomous work is open (switching `PATCH /v1/projects/{id}` to `revmux` alone without a bound review profile returns HTTP 409). An unbound project can still change its review mode before configuration.

To upgrade an **existing** project that was previously registered in `"coordinator"` mode, send an owner `PATCH /v1/projects/{id}` with its current `version` from `artelctl projects list --root "$REPO"` (`expected_version`), then confirm `"review_mode":"revmux"` in `artelctl projects list --root "$REPO"`.

2. Before restarting `arteld` with `--acp-config "$ACP_CONFIG"`, add a `review` block under `projects.<project-id>` in the private `0600` `$ACP_CONFIG` file; after restarting and updating `ARTEL_ENDPOINT` to the new printed port, confirm `artelctl projects readiness --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN" --project "$PROJECT"` exits `0` with `ready: true`, `configured.review_required_for_new_requests: true`, and `checks.review.status: "pass"` before calling `requests create`. All paths must be canonical absolute paths outside the project checkout, daemon data dir, and `<canonical-data-dir>.reviews`; `revmux` runs with a stripped environment (`HOME`, isolated `TMPDIR`, `PATH`), `--no-tui`, `--codex-sandbox` (default `"read-only"`), and never `--force` or `--markdown`:

```json
"review": {
  "binary": "/home/owner/.local/bin/revmux",
  "config_dir": "/path/to/private/revmux-config",
  "home": "/path/to/private/revmux-home",
  "path_dirs": ["/usr/local/bin"],
  "timeout_seconds": 900,
  "initial_profile": "hybrid",
  "confirm_profile": "hybrid-final",
  "max_rounds": 3,
  "codex_sandbox": "read-only"
}
```

3. Provision the profiles in the trusted configuration directory. For the pilot, copy the reviewed `prompts/profiles/hybrid.md` and `prompts/profiles/hybrid-final.md` from the owner's trusted revmux installation into `$REVIEW_CONFIG_DIR/prompts/profiles/` along with any custom prompts they reference. A fresh configuration may lack `hybrid`. Check the resolved profiles from an empty directory outside any checkout using the binary, home and config directory from the review block.

```sh
(cd "$(mktemp -d)" && HOME="$REVIEW_HOME" "$REVMUX" --config-dir="$REVIEW_CONFIG_DIR" config |
  jq -e '[.profiles[].name] | (index("hybrid") != null and index("hybrid-final") != null)')
```

- `timeout_seconds` defaults to `900` (max `3600`), optional `idle_timeout_seconds` and `hard_timeout_seconds` (omitted by default so existing binding digests remain unchanged; forwarded as `--idle-timeout` / `--hard-timeout` when set, bounded by `timeout_seconds` and `idle_timeout_seconds <= hard_timeout_seconds`), `max_rounds` defaults to `3` (max `5`), `initial_profile` defaults to `"hybrid"`, `confirm_profile` defaults to `"hybrid-final"`, and `agy_bin` may optionally name an absolute `agy` executable. If omitted, Artel explicitly selects `agy` on its review PATH, overriding the revmux configuration file. Before running reviewers, Artel reads the selected roster, stages, and effective `knobs` (`idle-timeout`, `hard-timeout`) from `revmux config` and checks their executable paths against protected directories.
- Structured review diagnostics: non-passed `RequestReview` records persist a privacy-safe `diagnostic` (`category`, `stage`, `reason_code`, `applied_limits`, `next_step`) separating `synthesis_failed` (preserving completed `find` source counts such as `4/4` from `stages/1-found.json` while keeping `state: "error"` and `gate_passed: false`), `incomplete_roster` (`degraded`, e.g. `1/2` with degraded finder names and applied `idle-timeout`), `code_findings` (`failed` in `gate`, disallowing same-head retry), `find_failed`, `verify_failed`, `preflight_failed`, `execution_error`, and `interrupted`. `artel status` surfaces the stop reason alongside `artelctl requests reviews --request <UUID>` without bypassing mandatory review or advising `artel retry`.
- Requirement latching and visibility: `review_required` in `WorkRequest` responses reflects the effective policy (`true` if latched or `project.review_mode == "revmux"`) while open, and the latched value once closed. Starting a request latches `review_required=1` when `review_mode == "revmux"`; downgrading the project or omitting `--acp-config` later never waives the check on `close`.
- Fail-closed worker boundaries: if a project with mandatory review lacks `projects.<id>.review` in `--acp-config`, `request-review` returns HTTP 409 (`conflict`), startup reconciles any saved `pending` review rounds to `error` with an owner notice, and `close` stays blocked (`409`).
- Outcome rules: only a valid JSON report with `gate_passed: true`, `gating_count: 0`, complete `sources` (`reported == expected`), and empty `sources.degraded` passes (exit code `1` with minor-only findings is valid). A `degraded` round blocks `close`, notifies the owner, and wakes the coordinator, who may request one explicit retry with `--retry-of REVIEW_ID` within `max_rounds`. After `error` or `interrupted`, inspect the last round and send the coordinator an owner message before an explicit retry. The retry uses a fresh revmux task because the previous task may already have archived a passing report.
- The total round budget applies across all tasks for a request (configured base `max_rounds` 1–5, default 3). An owner message cannot reset it. At exhaustion, inspect `artelctl requests review-budget --request "$REQ"`; without restarting `arteld`, the owner may grant up to 3 explicit bounded `+1` continuations via `artelctl requests review-continue` (effective per-request ceiling up to 8 rounds) on a newly verified revision or latest incomplete round, or close an externally completed request via `artelctl requests close-external`. A failed gate still prevents normal `close`.
- Manual Pi observation and `artelctl results submit` / `reviews attach` remain a separate owner workflow outside autonomous `revmux` reviews.

### Submit, follow and recover a request

Follow the `$REQUEST` created by the readiness-gated step above from **Shell 2** without creating a second request (for any later request, gate `requests create` on `projects readiness` the same way):

```sh
# Shell 2 (uses PROJECT and REQUEST from the readiness-gated step above)
requests() { "$ARTELCTL" requests "$@" --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN"; }
requests list --project "$PROJECT"
requests show --request "$REQUEST"
requests cards --request "$REQUEST"
requests cards --request "$REQUEST" --format text
requests card --request "$REQUEST" --card "$CARD" --format text
requests transitions --request "$REQUEST" --card "$CARD" --format text
requests channel --request "$REQUEST"
requests decisions --request "$REQUEST"
requests reviews --request "$REQUEST"
requests result --request "$REQUEST"
requests result --request "$REQUEST" --format text
```

The submitter can disconnect after `create`. The project list shows upstream request states, `protocol_version`, `review_required`, and any prepared `workspace` binding (`{base_revision, branch, path, state}`, or `null` before preparation). `requests cards`, `requests card`, and `requests transitions` default to `--format json` and also support `--format text` to inspect downstream stage, `review_status`, `review_round`, intermediate `acceptance` (including pinned dependency versions), computed read-only `dependencies_ready` and `unsatisfied_dependencies` (evaluated on read without changing stored records or mutation receipts), structured transition `action` markers, assigned developer, dependencies, and revision. Reviews (`requests reviews`, `requests review --review REVIEW_ID`) expose the coordinator's and owner's chronological `revmux` rounds, checked `base_revision..head_revision` ranges, card versions, findings, and stop reasons.

On direct `start` (even when no ACP workers are configured) or before the first ACP turn, Artel pins `base_revision` once from the registered repository `HEAD` and prepares a local branch `artel/request/<request-id>` and linked Git worktree under the private `0700` sibling directory `<canonical-data-dir>.worktrees/<request-id>` outside daemon data, registered checkout, profile homes and credentials. Manual workspace operations (`start`, `move`, `close`, `request-review`) have a 90-second server budget. Checkout itself can take up to 60 seconds. Once accepted, `start` continues if the client disconnects. While the request is still in `todo`, a retry can reuse a prepared binding. Subsequent turns keep that base. After a successful `start`, repeating the same operation with the original idempotency key replays the saved response verbatim. A new key returns HTTP 409. Receipts from before schema v12 may omit `workspace`, and receipts from before schema v13 may omit `review_mode` or `review_required`. Coordinator and developer turns run inside that request worktree so the owner's registered checkout, branch and uncommitted edits stay untouched.

`workspace.state` (`binding`, `ready`, `cleaning`, or `cleaned`) reports the **stored SQLite binding state**, not live filesystem availability: active ACP turns and revision-checked mutations (`move` to review/later stages or in-stage `accept`/`resubmit`, `request-review`, and `close`) verify the live worktree checkout and Git identity separately. For an ordinary simple request, `add-card` creates a ready `planned` card and wakes its developer immediately with no extra consultation turn. For a complex or risky request, the coordinator may selectively hold a `planned` card with `add-card --title TITLE --consultation` (`consultation: "pending"`, which does not wake development yet) and send an addressed consultation message (`message --recipient CARD_ID`) containing the goal, constraints, initial assumption, and risk question; while `consultation == "pending"`, the core rejects `move` to `development` (`HTTP 409`) so the developer inspects the local repository and replies once via `message --recipient coordinator` without starting implementation or triggering a false block, and only the coordinator may explicitly revise and release the card via `approve-card --card CARD_ID --expected-version VERSION --reason TEXT [--title UPDATED_TITLE] [--depends-on UUID ... | --clear-depends-on]` once the request channel records an ordered exchange (`coordinator -> CARD_ID` followed by `CARD_ID -> coordinator`, without parsing message text) and the developer's consultation turn is no longer active (`HTTP 409` on premature approval without changing version, transitions, or wake; `consultation: "resolved"`, recording a `planned -> planned` transition with `action: "approve_consultation"` in `review_flow_v1`—preserving any replaced `depends_on` list for interval-accurate dependency-wait metrics—and waking the developer once dependencies are ready; developer and owner calls return `HTTP 403`). Only a card's developer can move an approved `planned -> development` and `development -> review` with `revision` matching the verified worktree `HEAD` and bound branch tip strictly after `base_revision`. In new **`review_flow_v1`** requests (see [In-stage review flow, intermediate acceptance, and dependencies (`review_flow_v1`)](#in-stage-review-flow-intermediate-acceptance-and-dependencies-review_flow_v1)), review acceptance, rework, and resubmission happen inside the card's current post-submission stage via `--review-action accept|rework|resubmit`, cards never transition manually to `done`, and `close` transitions all intermediately accepted cards to `done` atomically; pre-v0.3.0 legacy requests (`protocol_version` omitted) retain the original coordinator transitions (`review|testing|pull_request|release -> done` and rollback to `development`). Once all cards are ready (valid intermediate acceptance in `review_flow_v1`, or `done` in legacy requests), the coordinator verifies the original scenario on the final or integrated revision; when `review_required` is true, the coordinator invokes `requests request-review --revision REV --verification SUMMARY [--card-version ID@VERSION ...] [--retry-of UUID]` and releases the project slot so the daemon runs `revmux` under `<canonical-data-dir>.reviews`. `close` rejects blocked requests (in `review_flow_v1`, regardless of `review_mode`), unreviewed or stale targets (even with `--reason` on prior moves) unless the latest review round is `passed` for the exact `request_id`, `base_revision`, `head_revision`, and pre-close card versions. A configurable project concurrency limit (`max_concurrent_requests` in `--acp-config`, default `1`, max `8`, rejecting explicit `null`, `0`, and out-of-range values) rotates fairly among requests with ready ACP or `revmux` work in one unified queue order, while strictly enforcing at most one active executor per request/worktree (keeping a no-longer-ready setup claim held until adapter cleanup finishes); scheduling and `profile_key` stay keyed to the registered root rather than the worktree path. Posting a question wakes its recipient; once the asking turn finishes waiting for an owner decision (or when setup enters `setup_retry_backoff`), the slot is released without blocking other ready requests. Projects sharing a canonical pinned checkout path enforce the strictest active limit across that root regardless of claim order (never summing limits and still counting active archived work while keeping independent roots unstarved), whereas distinct checkout paths and projects run concurrently. The channel records explicit addressed messages. Use `--after NEXT_AFTER` for subsequent pages when a list reports a nonzero `next_after`.

An owner decision identifies the question, scope, options and recommendation. Set `DECISION` to its ID and `CHOICE` to an exact proposed option. The recorded answer wakes its author in that request. To inspect a review return or an external `revmux` round, set `CARD` or `REVIEW` to its UUID and inspect transitions or review details. When closing a request, the coordinator must provide a non-empty owner `--summary` (valid UTF-8, up to 8192 UTF-8 bytes, without duplicating the structured SHA, path, or local-delivery status; `request-review` does not take `--summary`), which is stored atomically alongside the coordinator's verification, exact Git revision and card versions. `show` and `result` retain `workspace` alongside `result`, leaving the local branch and worktree available for inspection (`git diff "$BASE..$REV"`, `git log "$BASE..$REV"`) without modifying the main checkout. `requests result` outputs structured JSON by default (`--format json`, preserving `summary`, `verification`, `cards`, `revision`, and `workspace` for agents and scripts); pass `--format text` for a human-readable summary showing the stored `summary`, full verified SHA, branch and worktree path when present, and an explicit note that delivery is local and unpublished. Text mode sanitizes ANSI/control sequences only at display time while preserving UTF-8 and line breaks, omits card lists and raw `verification` when `summary` is present (falling back to `verification` with an explicit note on legacy results without `summary`, or reporting that no result is recorded yet without assuming request state), and can be re-read after a daemon restart without invoking any model.

Autonomous role and workflow guidance in `internal/app/acp.go` is shared across Codex, agy, Pi, and Claude Code (manual Pi observation/delivery stays separate), while the Artel transport instructions match the session channel: turns with the attached stdio MCP bridge (whether selected explicitly via `artel_transport: "mcp"` or automatically for sandboxed `agy`) receive `artel_*` MCP tool instructions (including `artel_save_plan` with `card_ids` and `idempotency_key`), whereas CLI-transport turns retain the `artelctl requests` CLI prompt. Developers are no longer instructed to take a mandatory clarification turn before implementing clear work—they may move `planned -> development -> review` in a single turn while keeping real addressed clarifications available via `requests message --recipient coordinator`, and when a card has `consultation: "pending"` they inspect the codebase and return a grounded planning proposal without modifying files or moving the card. Assignment credentials remain strictly scoped to the single request: `artelctl requests decisions` returns only the current request's decisions and gives agents **no automatic access** to decisions, channels, or history of other requests (even within the same project). To carry a still-valid prior owner decision into a new request, state the confirmed choice and its scope explicitly in the new request's `--goal` or maintain it in active project documentation inside the repository. The core (`arteld`/SQLite/HTTP) enforces request-scoped authorization, direct developer submission without a required message, durable card consultation gating (`add-card --consultation`, `HTTP 409` on `move` while `consultation: "pending"`, coordinator-only `approve-card` requiring a recorded ordered `coordinator -> card -> coordinator` channel exchange and no active/unfinished consultation turn before approval, version CAS, cycle-checked `--depends-on`, `planned -> planned` audit transition, and restart-safe wake/handoff), dependency checks (`--depends-on`), non-blocking owner decision waits and blocking `close` while an open owner decision remains unanswered (never treating silence as consent), mandatory close `--summary`, the boolean `ready` field in HTTP `GET /v1/projects/{id}/readiness` (mapped by `artelctl projects readiness` to CLI exit codes `3` for `ready=false` and `0` for `ready=true`), and unchanged `revmux`/delivery/role boundaries; deciding when to consult a developer vs create a direct card, formulating the consultation prompt, staying read-only in the worktree during consultation, choosing decomposition, reversible technical details, semantic/scope applicability of prior confirmed decisions, recording rationale on a ready card without ending a turn on an informational message to `owner`, and when a real clarification or owner `ask` is warranted is model guidance rather than a server-enforced constraint (unit tests verify only that each role's guidance block is wired into `assignmentPrompt`, not live model adherence).

```sh
requests answer --request "$REQUEST" --decision "$DECISION" --choice "$CHOICE"
requests transitions --request "$REQUEST" --card "$CARD" --format text
requests review --request "$REQUEST" --review "$REVIEW"
requests result --request "$REQUEST"
requests result --request "$REQUEST" --format text
```

#### In-stage review flow, intermediate acceptance, and dependencies (`review_flow_v1`)

Every new request created by `arteld` automatically records `"protocol_version": "review_flow_v1"` on the `Request` JSON record (never a client flag or profile option). Pre-v0.3.0 requests with `protocol_version` omitted stay on the legacy protocol without mixing protocols inside a request; requests with any unknown `protocol_version` are rejected fail-closed for writes (`HTTP 409`) and skipped by ACP/review scheduling without blocking neighboring requests.

**Transitions, roles, and structured `CardTransition.action` markers:**

In `review_flow_v1`, `artelctl requests move` (`POST /acp/v1/requests/{request}/cards/{card}/transition`) keeps `--state` (`state`) required and accepts optional `--review-action accept|rework|resubmit` (`review_action`). When `--review-action` is supplied, `--state` must match the card's current post-submission stage (`review`, `testing`, `pull_request`, or `release`). Manual moves to `done` and rollbacks from `review` (or later stages) to `development` are rejected (`HTTP 409`). Consultation approval (`approve-card`, `planned -> planned`) remains separate and must not be confused with intermediate acceptance (`--review-action accept`).

| Operation | Role | CLI / HTTP input | Git & dependency rules | Resulting state & `CardTransition.action` |
| --- | --- | --- | --- | --- |
| Start work | Developer | `--state development --expected-version V` | All direct `depends_on` cards hold valid intermediate acceptance; no `--revision` | `planned → development`, `action: "start"` |
| First submission | Developer | `--state review --expected-version V --revision SHA` | `RequireTip=true` (branch tip & worktree `HEAD`, strictly after `base_revision`); direct deps accepted | `development → review`, `review_status: "pending_review"`, `review_round: 1`, `action: "submit"` |
| Intermediate acceptance (or re-acceptance) | Coordinator | `--state <stage> --review-action accept --expected-version V --reason TEXT` (`--revision` optional, must match stored SHA if sent) | `RequireTip=false` (stored SHA in `(base_revision, tip]`, no SHA substitution); direct deps accepted | Same stage, `review_status: "accepted"`, `acceptance` pins `{version, revision, author, reason, accepted_at, dependencies}`, `action: "accept"` |
| Request rework | Coordinator | `--state <stage> --review-action rework --expected-version V --reason TEXT` (must omit `--revision`) | No workspace tip check; clears `revision` and `acceptance`; wakes developer via normal work-wake | Same stage, `review_status: "rework_requested"`, `action: "rework"`; if card was accepted, transitively invalidates dependents (`action: "dependency_invalidated"`) |
| Resubmit fix | Developer | `--state <stage> --review-action resubmit --expected-version V --revision NEW_SHA` | `RequireTip=true`; card in `rework_requested`; direct deps accepted | Same stage, `review_round++`, `review_status: "pending_review"`, `revision: NEW_SHA`, `action: "resubmit"` |
| Post-submission stage advance | Coordinator | `--state testing\|pull_request\|release --expected-version V --reason TEXT` (no `--review-action`) | `RequireTip=false`; card not in `rework_requested`; direct deps accepted | `review→testing`, `testing→pull_request`, or `pull_request→release`, `action: "stage_advance"` (does not bypass acceptance) |
| Consultation approval | Coordinator | `approve-card --expected-version V --reason TEXT` | Ordered `coordinator → card → coordinator` exchange & idle consultation turn | `planned → planned`, `consultation: "resolved"`, `action: "approve_consultation"` |
| Atomic request close | Coordinator | `requests close --revision REV --verification TEXT --summary TEXT [--card-version ID@V ...]` | All cards hold valid intermediate acceptance, no active block or developer turn, no pending directed developer turn for an ACP coordinator, decisions answered, passed `revmux` if required, and all pinned `acceptance_criteria` checks passed (or explicitly waived by owner) on the exact final SHA | Stores pre-close `Result.cards` and `Result.acceptance_checks`, then sets every card `state: "done"`, `version++`, `action: "close_done"`, emits `card_done` per card before `request_completed` |

**Example on a dependent chain A → B (CLI and matching HTTP payloads):**

Assume card `A` (`$CARD_A`) and dependent card `B` (`$CARD_B`, created with `add-card --title "B" --depends-on "$CARD_A"`) belong to request `$REQUEST` (`protocol_version: "review_flow_v1"`). In the manual walkthrough below, `$COORD_MANUAL`, `$DEV_A_MANUAL`, and `$DEV_B_MANUAL` are owner-issued manual participant credential files created via `artelctl requests credential --request "$REQUEST" --participant coordinator|"$CARD_A"|"$CARD_B" --output <path>` (which have no per-turn claim and stay reusable across steps). In autonomous ACP execution, each turn receives a fresh turn-scoped `--agent-file` with a turn `claim` that expires when the turn ends (for example, before `revmux` executes or between initial submission and rework), so each ACP turn uses its own active credential file and sends `Authorization: Bearer <token>`, `X-Artel-Participant: coordinator|<card-uuid>`, `X-Artel-Claim: <active-turn-claim-uuid>`, and `Idempotency-Key: <uuid>`.

```sh
# 1. Developer A starts and submits SHA_A1 (B cannot start until A is accepted).
"$ARTELCTL" requests move --agent-file "$DEV_A_MANUAL" --card "$CARD_A" \
  --state development --expected-version 1
"$ARTELCTL" requests move --agent-file "$DEV_A_MANUAL" --card "$CARD_A" \
  --state review --expected-version 2 --revision "$SHA_A1"
# Equivalent HTTP: POST /acp/v1/requests/$REQUEST/cards/$CARD_A/transition
# {"state":"review","expected_version":2,"revision":"<SHA_A1>"}

# 2. Coordinator requests in-stage rework on A (A stays in review; rework_requested).
"$ARTELCTL" requests move --agent-file "$COORD_MANUAL" --card "$CARD_A" \
  --state review --review-action rework --expected-version 3 \
  --reason "Fix edge case in parser"
# Equivalent HTTP body: {"state":"review","review_action":"rework","expected_version":3,"reason":"Fix edge case in parser"}

# 3. Developer A commits SHA_A2 and resubmits inside review (review_round becomes 2).
#    (In autonomous ACP runs, this is a new Developer A turn with its own turn-scoped --agent-file.)
"$ARTELCTL" requests move --agent-file "$DEV_A_MANUAL" --card "$CARD_A" \
  --state review --review-action resubmit --expected-version 4 --revision "$SHA_A2"

# 4. Coordinator intermediately accepts A (A becomes v6, review_status="accepted", still NOT done).
"$ARTELCTL" requests move --agent-file "$COORD_MANUAL" --card "$CARD_A" \
  --state review --review-action accept --expected-version 5 \
  --reason "Parser edge case verified on SHA_A2"

# 5. Dependent B is now unblocked (card read reports dependencies_ready: true):
#    Developer B starts (v2) and submits SHA_B1 (v3); Coordinator accepts B (B becomes v4, pins A@v6:SHA_A2).
"$ARTELCTL" requests move --agent-file "$DEV_B_MANUAL" --card "$CARD_B" \
  --state development --expected-version 1
"$ARTELCTL" requests move --agent-file "$DEV_B_MANUAL" --card "$CARD_B" \
  --state review --expected-version 2 --revision "$SHA_B1"
"$ARTELCTL" requests move --agent-file "$COORD_MANUAL" --card "$CARD_B" \
  --state review --review-action accept --expected-version 3 \
  --reason "Consumer verified against A@v6"

# 6. Suppose a later check finds a defect in A: Coordinator requests rework on A (A becomes v7).
#    In the same transaction, B is automatically invalidated (B becomes v5, review_status="reverify_required",
#    action="dependency_invalidated", acceptance cleared, revision SHA_B1 preserved; independent card G untouched).
"$ARTELCTL" requests move --agent-file "$COORD_MANUAL" --card "$CARD_A" \
  --state review --review-action rework --expected-version 6 \
  --reason "Fix follow-up finding in A"

# 7. Developer A resubmits SHA_A3 (A becomes v8, review_round=3) and Coordinator re-accepts A (A becomes v9).
"$ARTELCTL" requests move --agent-file "$DEV_A_MANUAL" --card "$CARD_A" \
  --state review --review-action resubmit --expected-version 7 --revision "$SHA_A3"
"$ARTELCTL" requests move --agent-file "$COORD_MANUAL" --card "$CARD_A" \
  --state review --review-action accept --expected-version 8 \
  --reason "Re-verified A on SHA_A3"

# 8. Coordinator inspects B's preserved SHA_B1 on the updated base and either:
#    (a) explicitly re-accepts B without a dummy commit (B becomes v6, pins A@v9:SHA_A3):
"$ARTELCTL" requests move --agent-file "$COORD_MANUAL" --card "$CARD_B" \
  --state review --review-action accept --expected-version 5 \
  --reason "B still passes against A@v9 without code changes"
#    or (b) explicitly requests rework on B (--review-action rework) so Developer B commits a fix and resubmits.

# 9. Request-level review (when review_required=true) and atomic close pin the PRE-CLOSE accepted versions (A@9, B@6):
"$ARTELCTL" requests request-review --agent-file "$COORD_MANUAL" \
  --revision "$INTEGRATED_SHA" --verification "All tests pass" \
  --card-version "$CARD_A@9" --card-version "$CARD_B@6"
# After revmux passes (in autonomous ACP runs, a fresh post-review coordinator turn closes using its new turn-scoped --agent-file):
"$ARTELCTL" requests close --agent-file "$COORD_MANUAL" \
  --revision "$INTEGRATED_SHA" --verification "All tests pass" \
  --summary "Implemented A and B and verified integrated behavior." \
  --card-version "$CARD_A@9" --card-version "$CARD_B@6"
```

**Pre-close accepted versions vs final `done` versions:**

- `request-review` and `close` pin the **pre-close accepted card versions** (in the example above, `A@9` and `B@6`). `RequestResult.cards` records that exact verified pre-close `{card_id, version, revision}` snapshot so `revmux` verification, `DeliveryGroup` consumers, and audit records match the reviewed candidate set directly.
- Inside the same atomic `close` transaction, after all checks pass and `RequestResult` is written, Artel advances every card to `state: "done"` with a new final version (`version + 1`, i.e. `A@10` and `B@7`), appends a `CardTransition` with `action: "close_done"`, and emits one `card_done` event per card before emitting `request_completed`.
- Before `close`, zero `card_done` events are emitted. On rollback, zero cards become `done`. Repeating `close` with the same `--request-id` replays the stored receipt without duplicating events or transitions. Closing a blocked request externally via `requests close-external` records `closed_external` and leaves cards non-`done`.

**Mandatory review budget, owner pause mode, and bounded continuation (`requests review-budget`, `requests review-pause|review-resume`, `requests review-continue`, schema v48–v49):**

- When mandatory `revmux` rounds hit the configured limit (including `candidate_review` tech-op rounds or technical `error`/`degraded` rounds), inspect the budget breakdown via `GET /acp/v1/requests/{request}/reviews/budget` (`artelctl requests review-budget --request "$REQ"`; also embedded as `review_budget` on `requests show` for owner and coordinator). The report separates verified `passed`/`failed` verdicts from `technical_error_rounds`, `incomplete_roster_rounds`, `interrupted_rounds`, and `candidate_review_error_rounds` without summing gating counts across different rounds, displays the active `pause` state, `candidate_revision`, `candidate_card_versions`, `review_base_revision`, `review_range`, `active_turn`, `available_actions` (and `available_actions_after_turn` while a turn is running), and `unavailable_reasons`.
- To iterate locally on fixes without spending another server review grant or triggering repeated coordinator `ask` prompts (or to freeze all orchestration until ready), the **owner** can enter a durable review pause via `POST /acp/v1/requests/{request}/reviews/pause` (`--mode local_rework|paused`) and later clear it via `DELETE /acp/v1/requests/{request}/reviews/pause?expected_pause_id=$PAUSE_ID` (`artelctl requests review-resume --request "$REQ" --expected-pause-id "$PAUSE_ID"`). Pass `--expected-block-event-id` **strictly while a review block is active** (`review_budget.current_review_block_event_id` is non-empty); **omit** `--expected-block-event-id` once the block has already been cleared (for example, when atomically answering a pending coordinator decision created with `ask --review-id` without waking the coordinator):
  ```sh
  # Case A: request is currently review-blocked (expected_block_event_id required)
  "$ARTELCTL" requests review-pause \
    --request "$REQ" --mode local_rework \
    --expected-review-id "$LATEST_REVIEW_UUID" \
    --expected-block-event-id "$CURRENT_REVIEW_BLOCK_EVENT_UUID" \
    --reason "Run local verification cycles before spending next server grant"

  # Case B: review block already cleared and coordinator asked a review-bound decision (omit expected_block_event_id)
  "$ARTELCTL" requests review-pause \
    --request "$REQ" --mode local_rework \
    --expected-review-id "$LATEST_REVIEW_UUID" \
    --decision-id "$REVIEW_DECISION_UUID" --choice "Local rework" --responder-kind initiator_agent \
    --reason "Run local verification cycles before spending next server grant"

  # Clear pause when ready (CAS-pinned to pause_id)
  "$ARTELCTL" requests review-resume --request "$REQ" --expected-pause-id "$PAUSE_ID"
  ```
  While `mode=local_rework` is active, each newly accepted candidate HEAD emits a deduplicated durable `review_candidate_ready` event (visible via `requests events`, `requests watch --until attention`, and `--kind review_candidate_ready --consumer ...` / `event-deliveries`). While `mode=paused` is active, orchestration is frozen and `requests message` / rework transitions return HTTP `409`.
- To re-check a newly verified revision (or explicitly retry the latest incomplete `error`/`degraded`/`interrupted` round) without resetting history, duplicating the request, or weakening the mandatory `revmux` gate, only the **owner** may invoke `POST /acp/v1/requests/{request}/reviews/continue` (passing every `--card-version ID@VERSION` for multi-card integrated requests, `--expected-pause-id "$PAUSE_ID"` whenever a review pause is active, and optionally answering a pending review-bound decision via `--decision-id` + `--choice`):
  ```sh
  "$ARTELCTL" requests review-continue \
    --request "$REQ" --revision "$NEW_SHA" \
    --verification "Verified fixes for remaining findings" \
    --reason "Previous technical/degraded rounds consumed base budget; re-check new SHA" \
    --card-version "$CARD_A@10" --card-version "$CARD_B@7" \
    --expected-review-id "$LATEST_REVIEW_UUID" \
    --expected-block-event-id "$CURRENT_REVIEW_BLOCK_EVENT_UUID" # required only while review-blocked; omit after owner message lifted block
  ```
- Each owner grant atomically adds `+1` round in `request_review_grants` (strictly capped at `3` grants per request, effective max `8`), clears any active `request_review_pauses` row, queues the new `pending` review bound to `--revision`, rejects unchanged failed SHAs, stale block/review IDs, or active turns/checks/tech-ops/research with HTTP `409`, and replays byte-identically under the same `--request-id`. Artel never auto-bypasses review limits.

**Compatibility and schema v36–v38 upgrade boundaries:**

- Opening or upgrading a database runs the existing v34 → v35 legacy-epic check (`migrateLegacyEpicRemoval`) and then advances `PRAGMA user_version` through **36** (`migrateReviewFlowV36`), **37** (`migrateFlowV37`, additive flow tables), and **38** (`migrateACPHandoffV38`, additive claim receipt links, turn start snapshots, and handoff fact markers) inside the same migration transaction, without historical backfill and leaving existing records untouched (no database reset is required for clean databases).
- Pre-v36 binaries fail closed on a v36 database before recovery or scheduling; pre-v38 binaries fail closed on v38 databases. Rolling back to older binaries requires restoring a pre-upgrade backup alongside the matching older binaries.
- Pre-v0.3.0 requests (`protocol_version` omitted) continue using legacy transitions, legacy ACP instructions, and legacy history without rewriting existing transitions, results, or receipts.

#### Verifying selective planning consultation on a live pilot

After verifying `artelctl projects readiness --project "$PROJECT"` exits `0`, confirm both paths on a real pilot project without touching production data or global settings:

1. **Ordinary simple request (no extra consultation turn):** submit a clear, narrow single-card goal via `requests create`, wait for completion, and inspect:
   ```sh
   requests cards --request "$SIMPLE_REQ" | jq '.items[] | {id, title, state, consultation, version}'
   requests transitions --request "$SIMPLE_REQ" --card "$SIMPLE_CARD" | jq '.items[] | {from, to, author, version}'
   "$ARTELCTL" stats request --request "$SIMPLE_REQ" --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN" | jq '{turns: .reliability.prompted_turns, blocks: .reliability.blocked_turns}'
   ```
   Expected: `consultation` is absent (`null`), `transitions` starts directly with `planned -> development` (no `planned -> planned` approval step), and no extra consultation turn occurs.
2. **Complex/risky request (selective pre-implementation consultation):** submit a goal with architectural trade-offs or repository risks worth checking before coding, then inspect the recorded exchange and decision change:
   ```sh
   requests cards --request "$COMPLEX_REQ" | jq '.items[] | {id, title, state, consultation, depends_on, version}'
   requests channel --request "$COMPLEX_REQ" | jq '.items[] | {author, recipient, text}'
   requests transitions --request "$COMPLEX_REQ" --card "$COMPLEX_CARD" | jq '.items[] | {from, to, author, version, reason}'
   "$ARTELCTL" stats request --request "$COMPLEX_REQ" --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN" | jq '{turns: .reliability.prompted_turns, blocks: .reliability.blocked_turns, rework: .quality.rework_returns, owner_decisions: .autonomy.owner_decisions_asked}'
   ```
   Expected:
   - `channel` shows the coordinator's initial addressed question to `$COMPLEX_CARD` (goal, constraints, assumption, risk question) followed by the developer's grounded reply referencing actual repository code/risks.
   - `cards` shows `consultation: "resolved"` (after being `"pending"` during consultation) and the updated `title` and/or `depends_on` reflecting the developer's remark.
   - `transitions` shows the coordinator's `planned -> planned` approval transition (`version: 2`) with `--reason` explaining how the remark changed the plan **before** the developer's `planned -> development` transition (`version: 3`).
   - `stats request` shows `blocks: 0` (clean handoff with no false block), `rework: 0` from premature implementation, and `owner_decisions: 0` unless a genuine product choice was required.

During a pending consultation, the developer must reply to the coordinator. If the developer only informs the owner and nobody can continue, Artel blocks the developer assignment and emits `work_blocked` (`stalled`, `no_handoff`). After checking the channel and workspace, the owner can message that developer to resume the consultation and send the missing reply.

#### Optional role planning skill for pre-implementation consultation

Each role profile (`coordinator` and `developer`) in the private `0600` `--acp-config` file may independently declare an optional `planning_skill` block (for example `planning-make`; the core never hardcodes a skill name or adapter-specific branch):

```json
"planning_skill": {
  "name": "planning-make",
  "file": "/srv/artel/private-skills/planning-make/SKILL.md",
  "on_missing": "block"
}
```

- `name` (required): safe ASCII identifier (1–64 bytes, first character ASCII alphanumeric `[A-Za-z0-9]`, remaining characters `[A-Za-z0-9._-]`, no `..` or path separators).
- `file` (optional): clean canonical absolute path to an owner-owned regular UTF-8 skill file up to `32 KiB` (`32768` bytes), free of symlinks and group/world write bits on both file and parent directory, and outside `DataDir`, `TokenFile`, grants, reviews, worktrees, and the project repository/common directory. Checked strictly during consultation preflight (never added to global workspace forbidden roots, so an unconfigured or misconfigured `file` path—even under `<data-dir>.worktrees`—never breaks `projects readiness`, simple requests, or other projects without `planning_skill`). Use `file` for profiles whose adapter disables user customizations by default (such as `agy --include-default-customizations=false`) without enabling global customizations or copying skills into the repository. Omit `file` to rely on the adapter session's own available skills list.
- `on_missing` (required whenever `planning_skill` is set): `"block"` or `"fallback"`.
- **Strict consultation gating and two-way session isolation:** Artel activates `planning_skill` **only** when a turn runs during a pending consultation (`state == "planned"` and `consultation == "pending"` for the developer's card, or any `planned + pending` card in the request for the coordinator across all card pages). Simple requests, coordinator turn 1 before any pending card, development/review/rework/close turns when no card is pending, and profiles without `planning_skill` keep unchanged prompts, `profile_key`, and `session/load` behavior (even a missing `file` with `on_missing: "block"` never affects a simple request). On mixed multi-card requests where the coordinator wakes for another action (such as reviewing one card) while a different card is still `planned + pending`, that coordinator turn is treated as consultation-active (it starts a fresh unpersisted session and runs consultation `file` preflight, which can block if the coordinator's `file` is missing under `"block"` or unsafe). On an active consultation turn, Artel starts a fresh session (`PreviousSession = ""`) and clears the persisted session handle while keeping `profile_key` unsplit so planning-skill context never leaks into development or review via `session/load`, while normal session reuse resumes outside consultation.
- **Missing/unsafe outcomes, core guarantees vs. agent guidance, and privacy:**
  - *Core guarantees (enforced by `arteld` before or around adapter execution):* strict `planning_skill` schema validation; consultation-only activation and two-way session isolation; atomic symlink-free preflight reading of `file` (`<= 32 KiB`, UTF-8, owner-owned, non-group/world-writable, outside protected daemon/repo/worktree paths and distinct from secrets) with path-free inlining; unconditional fail-closed `work_blocked` (`FailurePreflight`, static message without path or content) on any unsafe `file` even when `on_missing` is `"fallback"`; deterministic `work_blocked` (`configured planning skill file is unavailable`) on missing `file` with `"block"`; explicit fallback prompt notice on missing `file` with `"fallback"`; standard `work_blocked` (`stalled`, `turn ended without a recorded handoff`) when an agent ends a turn with zero mutations; HTTP `409` rejecting premature `approve-card` before a recorded `card -> coordinator` reply; and zero paths or raw skill contents in `SafeMeta`, `acp_turns`, `projects readiness`, or `work_blocked` notices.
  - *Agent prompt guidance and self-report limitations (not independently verified by the core):* when `file` is omitted, ACP v1 does not expose an adapter's internal skill catalog to the core, so the participant checks only its current session's available skills list and self-reports. Visibility in the list alone does not prove the skill was loaded or applied, and even an inlined trusted `file` may require an unavailable resource or a forbidden action. For both `name`-only and unapplicable inlined `file` cases, the prompt instructs both roles to follow `on_missing` without falsely claiming application: `"fallback"` explicitly notes unavailability/unapplicability and consults from the repository; `"block"` explicitly overrides normal consultation instructions and stops immediately **before any mutation or handoff** (no `message` including `owner` or `coordinator`, no `ask`, no `approve-card`, no `move`) so Artel stops the assignment fail-closed (`work_blocked`) even when another ready card exists in the same request, while keeping the consulted card `pending` and avoiding loops. Note that the resulting `work_blocked` (`stalled`, `turn ended without a recorded handoff`) is Artel's generic no-handoff diagnostic—do **not** treat it as core proof that the skill itself was unavailable; inspect the card, channel, and profile configuration before resuming.
  - Sending a prompt or inlining a trusted file **never** proves that a model loaded or followed the skill; actual skill contribution is judged from the repository-grounded channel proposal and the coordinator's `approve-card --reason` explaining what changed in the cards and why. The skill never expands permissions, edits files, commits code, launches other agents/review tools/sibling panes, or asks technical owner questions.

**Short operator check (isolated profiles, no global changes):**

1. Verify core gating, session isolation, `block`/`fallback`, multi-card zero-mutation stop/resume, worktrees-path isolation, trust boundaries, and zero leakage without live agents:
   ```sh
   go test ./internal/acp/... -run TestConfigPlanningSkill && \
     go test ./internal/app/... -run 'TestAssignmentPromptPlanningSkill|TestPlanningSkill'
   ```
2. On an isolated pilot profile with `planning_skill` configured (and `artelctl projects readiness --project "$PROJECT"` exiting `0` without disclosing skill paths or names):
   - Submit a simple single-card request and confirm it completes directly with zero consultation turns or blocks (even if `file` is absent under `on_missing: "block"`).
   - Submit a complex request that triggers `add-card --consultation`, then inspect `requests channel --request "$REQ"`, `requests transitions --request "$REQ" --card "$CARD"`, and `artelctl stats request --request "$REQ"`: confirm the developer's repository-grounded proposal and explicit skill-availability status (distinguishing core checks from session self-report), the coordinator's `approve-card --reason` recording what changed in the cards and why, normal completion after approval, and zero local paths or raw skill contents in channel messages or metrics.
   - To verify fail-closed enforcement and recovery:
     - *(Missing `file` + `"block"`):* point `file` to a non-existent path inside a private directory with `on_missing: "block"`, trigger a pending consultation, and confirm `requests channel --request "$REQ"` reports only the sanitized `configured planning skill file is unavailable` notice with no path.
     - *(Unavailable/unapplicable `name`-only or inlined `file` + `"block"`):* trigger a pending consultation when the skill cannot be loaded or applied, and confirm the agent performs zero mutations (no `message`, `ask`, or `approve-card`), `arteld` emits standard `work_blocked` (`stalled`, generic no-handoff reason), and `requests cards --request "$REQ"` still shows `state: "planned"`, `consultation: "pending"`.
     - *(Profile fix and resume):* after editing `$ACP_CONFIG` JSON, stop and restart the isolated `arteld` with the same `--data-dir "$ARTEL_DATA"`, `--token-file "$ARTEL_TOKEN"`, and `--acp-config "$ACP_CONFIG"`, update `ARTEL_ENDPOINT` to the restarted daemon's printed port, and resume the blocked participant (`coordinator` or `$CARD`) with an addressed owner message:
       ```sh
       "$ARTELCTL" requests message --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN" \
         --request "$REQ" --recipient "$PARTICIPANT" --text "Updated profile; resume consultation."
       ```

While `arteld` is running, two proven-transient pre-prompt setup conditions are retried automatically under one uniform rule across coordinator, developer, and all ACP profiles (Codex, agy, Pi), strictly before `StartACPPrompt`, with `ctx.Err() == nil` and confirmed process/descendant reaping:

- **Explicit `EX_TEMPFAIL` (exit code `75`)** on early adapter exit during `initialize`, `session/load`, `session/new`, or `session/set_config_option`, reported on the supervisor's dedicated status channel: up to 2 retries (3 total setup attempts) with exponential backoff (2s, then 4s).
- **Incomplete `configOptions` omitting the model selection option on a continuation**: when the same assignment `(request_id, participant)` with the same `profile_key` previously reached `StartACPPrompt`, and setup now receives a valid non-empty `configOptions` list before model selection that completely omits any model option (neither `category: "model"` nor `id: "model"`)—directly from `session/load` or from a clean `session/new` without a prior failed/empty `session/load` fallback—Artel schedules at most **1** additional launch in a new process with a fresh session (`session/new`, clearing the stored session so `session/load` is not reused on the problematic session) using the same configured model, explicit level, worktree, Artel context, and fresh claim-scoped credentials (never falling back to an adapter default model, never inspecting adapter names or remote error prose, and never collecting dialogue). This 1-retry limit is counted inside the shared 2-retry setup budget—never added on top of it—so combinations with `EX_TEMPFAIL` or setup restarts stay within 2 total setup retries. If the daemon restarts while that missing-model-option retry is pending and the configured profile's `profile_key` has changed, Artel blocks fail-closed before launching the adapter rather than sending the task to the changed profile (ordinary profile switches and standalone `EX_TEMPFAIL` retries remain unchanged). If `session/load` failed with an RPC/auth/wire error or returned empty `configOptions` and fell back to `session/new` in the same process, the same-process fallback still succeeds when `session/new` returns valid full options, but omitting the model option after such a fallback blocks immediately without scheduling another automatic retry.

A missing-model retry requires unambiguous JSON-RPC success responses for both `initialize` and the session operation. For example, an `initialize` response containing both `result` and `error: null` cannot authorize discarding the saved session. This extra check only governs missing-model recovery. Ordinary setup and the separate `EX_TEMPFAIL` rule are unchanged.

The shared retry budget, missing-model-option counter, cleared session, and backoff deadline are persisted in SQLite (`setup_retry_count`, `setup_missing_model_retries`, `setup_retry_after_ms`) so they survive daemon restarts without infinite retry loops (restarting mid-backoff preserves the existing `retry_after` deadline and remaining budget, and restarting during active `phase='setup'` applies the same backoff delay within the shared finite budget). While waiting in backoff, the project slot is released and the request rotates behind ready peers, no false `work_blocked` event or owner block notice is emitted, each attempt receives a fresh claim-scoped assignment credential (`X-Artel-Claim`, authorized **only** in `phase='running'` after `StartACPPrompt` and rejected with HTTP `401` during `setup` and once the attempt ends or retries, including reads and replays), and `artelctl stats request|project|task|agents` reports live `queue_reason: "setup_retry_backoff"` (`retry_after`, `setup_retry_count`), distinguishes `reliability.setup_only_attempts` from `reliability.prompted_turns`, and records the durable cause and recovery method in `reliability.by_failure_kind` (e.g. `config`), `reliability.by_recovery_mode` (`automatic_setup_retry` for `EX_TEMPFAIL`, `automatic_setup_missing_model_retry` for missing-model-option fresh-session recovery, `automatic_restart_requeue`, `owner_unblock`), `reliability.automatic_setup_retries`, and `reliability.follow_up_after_setup_retry` (once the fresh-session retry reaches `StartACPPrompt`, `acp_turns` records `session_reused: false`; if the retry fails during setup before prompt start, `session_reused` may remain `NULL`, while `automatic_setup_missing_model_retry` already keeps missing-model-option recovery distinguishable from `EX_TEMPFAIL` during `session/set_config_option` even when `loadSession` is unavailable). Repeated omission of the model option (or exhaustion of the shared setup budget) blocks fail-closed with one standard `work_blocked` event and a clear channel notice. Any other early exit (including unexplained `exit 1`, argument error `exit 2`, config error `exit 78`, silent `exit 0`, or signals), first-run or changed-profile missing model option (including profile changes before a pending missing-model-option retry), missing model option after a `session/load` error/empty fallback, missing specific model value in an offered model option, unusable model option (wrong type or empty options), level option failure, empty or malformed `configOptions`, explicit auth or RPC errors, permanent setup/config/protocol/worktree errors, cancellation, setup timeouts, unknown outcomes, and any failure or timeout after `StartACPPrompt` (`phase='running'`, including `exit 75`) never auto-retry and stop fail-closed with one standard `work_blocked` event and channel notice (while preserving already-committed handoffs).

A timeout during `running` means the daemon recorded the start of an attempt. It cannot establish delivery or execution from that phase alone. A durable completed handoff, such as a card submitted for review, survives a lost response. Otherwise, `requests channel --request "$REQUEST"` identifies the blocked participant and distinguishes a missing handoff from an interim action without confirmed completion. An interim action could be a message, a card change or a decision. Inspect the card, channel, worktree and any external effects before sending instructions to resume. Restarting the daemon preserves the block and does not repeat the prompt.

On restart, `arteld` reconciles interrupted assignments against durable handoffs (and applies the same finite setup retry budget to `phase='setup'` crash loops). An existing checkout in `binding` requires both the original base and the administrative marker written after successful checkout. A failed hook or an interruption before that marker requires manual inspection. Preserve any edits before resolving the partial checkout. If an outcome is unknown, a profile fails permanently, retry budget is exhausted, or a request worktree is missing, replaced, tampered with, or has ambiguous Git/branch state (before or after `ready`), `arteld` fails closed without recreating the directory, overwriting files or blindly retrying the adapter across restarts, and preserves any remaining files, refs and stored receipts. A blocked ACP assignment posts a sanitized `arteld` message to the owner. Direct API mutations report workspace failures in the HTTP response without posting a channel message. Inspect the card, channel, decisions, `workspace`, `stats`, and local Git history, and establish the outcome of any external action or restore the verified worktree state as needed. Correct profile or credential problems if needed and restart for config changes. Then set `PARTICIPANT` to the blocked address (`coordinator` or the card UUID) and send an owner message with the evidence and exact next action (which also resets the setup retry counter and records `owner_unblock`). For example, after independently verifying a commit exists, request review of that commit.

```sh
requests message --request "$REQUEST" --recipient "$PARTICIPANT" \
  --text "Verified local commit $REV exists. Review it before taking further action."
```

### Server-side recovery after a quiet `no_handoff` end_turn (schema v38)

For `review_flow_v1` requests, `arteld` has one server-side recovery path for a developer turn that finishes quietly with `end_turn` but without a recorded handoff (`handed_off=0`). It is the default behavior for the review-flow developer role and needs no profile setting. Legacy requests (`protocol_version` omitted), coordinator turns, the simplified `FinishACP` without observation, and `RecoverACP` never use this path.

**Admission (all required):** the turn is `phase='running'` with the current open claim, `PromptFinished`, `StopReason=end_turn`, successful process cleanup, no `setupReason`, error, timeout, context cancellation, or `IsRecovery`; `handed_off=0`; `HandoffClearance` is allowed (`denied` and `veto` are rejected, `unknown` is allowed, `clear` is not required, and `HandoffSignalComplete` is not set for working profiles). A permission denial (recorded where the client sends `cancelled`, independently of strict parsing of opaque tool data), an explicit `status=failed` on a current-session tool call (recorded leniently before strict payload validation and call tracking, excluding `session/load` history and updates provably belonging to another session; starting a `session/new` fallback or a conflicting new-session response clears stale session attribution so the replacement session's updates and failures are attributed to it while sticky denial, veto and uncertainty remain), an ambiguous terminal prompt response, a confirmed spontaneous nonzero adapter exit or spontaneous signal crash (for example SIGABRT/SIGSEGV, any spontaneous SIGPIPE, and an independent SIGKILL including an unreaped zombie or a process already exiting) after a successful `end_turn` (on normal prompt completion the daemon sends an explicit teardown marker and keeps ACP stdout open until supervisor cleanup finishes, while cancellation, failure, or unexpected lifetime EOF kills immediately; only the supervisor's own `SIGKILL` after bounded `SIGSTOP`/`Wait4(WNOHANG|WUNTRACED)` confirmation that the adapter was still running (unconfirmed stop falls back to immediate `SIGKILL` with `Teardown=false`) is expected teardown and does not veto, and ordinary turn classification is unchanged), and turn-deadline expiry during cleanup set `denied` or `veto` even when adapter telemetry is incomplete. The request is `review_flow_v1` and `in_progress`, the project is not archived, no review is active, the card belongs to the participant and is in `development`, and the workspace binding, repository binding, profile, and worktree are current; no addressed owner message to this participant appeared after the turn's start insertion mark. An owner instruction that was already recorded takes priority.

**Positive facts (both in the same claim and workspace):**
1. **Claim-linked receipt for moving the participant's own card to `development`.** A successful `move` receipt from `mutation_receipts` is linked to `(request_id, claim, participant)` by schema v38 `acp_claim_receipts` in the same transaction as the mutation (replayed old receipts do not create a new link or count as a new action). The receipt must show action `move`, author equal to the participant card, card belonging to the request, result state `development`, and current card version/revision matching the receipt result, with a confirmed `planned → development` transition. Manual or foreign mutations do not qualify.
2. **New clean verified `HEAD` against the recorded turn start.** Before prompting, `BeforePrompt` verifies the workspace read-only (expected branch, `HEAD` matches branch tip, clean tree) and stores the verified values with the owner-channel insertion mark in `acp_turn_starts` in the same `StartACPPromptWithMeta` transaction. If no snapshot was stored, the positive path is unavailable. At finish after adapter cleanup, the binding/profile/repository scope, clean tree (index, unstaged changes, non-ignored untracked, absence of `assume-unchanged`/`skip-worktree` index entries, and absence of indexed submodules / mode `160000` gitlinks; safe read-only primitives without filters, fsmonitor, or index writes; any stderr output from these recovery cleanliness queries, such as a Git warning about an unreadable directory that still exits `0`, counts as uncertainty), branch match, `HEAD != start_head`, and `start_head` ancestry are checked under the project workspace lock and a short `VerifiedWorkspace.WithLockedTip`, re-checking binding identity, registration, and the clean tree before opening the finish write transaction. Any Git uncertainty, dirty tree, or race excludes the path. No `reset`, `clean`, branch creation, commit, or test command runs in the request checkout.

**Message and durable record:** in the same immediate finish transaction, after all admission and fact checks and under the verified tip lock, `arteld` writes one addressed `ChannelMessage` from the developer card to `coordinator` using one fixed server template: an explicit server-side recovery marker, the fact that the card moved to `development`, the verified Git `HEAD` revision, and a request to inspect existing results before the next step. The template never contains model text, command output, or statements about tests, readiness, or acceptance; the revision comes only from verified Git. It writes one operation receipt in `mutation_receipts` with a stable deterministic UUID key derived from the claim and operation kind, plus a v38 marker in `acp_handoff_fact_messages` (unique per claim). Normal addressed-message schedule handling sets `directed=1` for the coordinator only (leaving `wake` unchanged, without unblocking a blocked coordinator, and without changing the developer's wake). The original turn closes as `completed` with `handed_off=1` and `blocked=0`; no additional model call, session/new, `session/prompt`, `acp_turns` row, claim, or grant is created. The card, review, acceptance, and owner decisions do not change; no `work_blocked`, notification, callback, or block reaction is emitted. If writing the fact message, its operation receipt, or the v38 marker fails, the savepoint rolls back and the previous `stalled`/`no_handoff` block path applies. A failure in a later turn-close write is not covered by that savepoint: the whole finish transaction rolls back, the turn remains open with its claim, and restart reconciliation records it as interrupted (`daemon_restart`).

**Limits and false wake risk:** a server-side fact message is not a review submission, test report, or proof of readiness. Because the coordinator can be woken by positive facts alone, a bug or race in card/receipt or Git verification could cause a **false wake** for incomplete work. The coordinator must manually verify the existing card, channel, workspace, verified commit, and any external results before deciding the next action, and must not repeat an external action. Denial, known error, timeout, cancellation, interruption, partial handoff (`handed_off=1/2`), unknown/failed Git state, owner intervention, closed/archived request, active review, changed binding/profile/card/dependencies, or a race yields zero server fact messages and the previous block or normal reconciliation. A crash before the finish commit writes nothing and leaves an ordinary interrupted/blocked turn; after commit exactly one message, receipt, and wake survive, and repeated events or restarts create no duplicates. Old blocked requests are never resumed automatically, and owner intervention remains required for existing blocks.

**Diagnostics and privacy:** `reliability.handoff_fact_messages` counts fact messages by the linked turn's `claimed_at` in `[from, to)` and `reliability.owner_unblocks_per_100_completed_turns` reports the nullable rate `100 × confirmed_owner_unblocks / completed_turns` (`null` when `completed_turns == 0`, e.g. `1/20 → 5`) alongside the absolute `confirmed_owner_unblocks` and `completed_turns` counters. Fact markers are joined to turns by `claim_id` without multiplying turn rows, so `usage` and cost are not inflated. Read them through the existing `artelctl stats project --project UUID --json` (no new route, CLI command, or screen). Public output never includes claim IDs, receipt keys, session identifiers, profile contents, or message text. A confirmed `owner_unblock` is recorded owner authorization, not proof of human participation; fixture acceptance does not prove a reduction in manual effort in operations.

**Schema v38 and rollback limit:** `migrateACPHandoffV38` runs additively after `migrateFlowV37` and adds `acp_claim_receipts`, `acp_turn_starts`, and `acp_handoff_fact_messages`. Historical rows are not backfilled or marked. Pre-v38 binaries reject a v38 database fail-closed; rollback requires restoring a pre-upgrade backup of `--data-dir` and `--token-file` together with matching pre-v38 binaries. The live pilot, comparable-task comparison, and any decision about old blocks remain separate owner steps; the pilot is not complete.

### Preserved native research executor and v34 → v35 compatibility

Artel now runs on a direct **`Request → tasks (RequestCard)`** workflow without parent epic entities. All epic goals and epic research queue entrypoints (`artelctl epic-goals`, `POST /acp/v1/projects/{project}/epic-goals*`, `--expected-epic-version`, and `epic_research_attempts` scheduling) were removed in the [Request-first cut](plans/completed/20261224-request-first.md).

- **Strict fail-closed SQLite v34 → v35 legacy-epic gate and v36 barrier (`ErrIncompatibleLegacyEpicData`, `migrateReviewFlowV36`):** Opening or upgrading a database runs `migrateLegacyEpicRemoval` (`internal/store/legacy_epic_migrations.go`) inside the migration transaction—and re-verifies it on every v35+ startup—before advancing `PRAGMA user_version` to **36** (`migrateReviewFlowV36`, without adding tables or rewriting v35 records) and before any recovery or scheduling runs. The v35 gate verifies all 14 real tables (rejecting missing or view-substituted tables) and refuses startup without recreating or modifying the database if it finds any `epic_goal_requests`, `epic_research_attempts`, `background_operations.kind='epic_research'`, `epic_work`, `result.epic_goal_version`, `request_plan_versions.record.epic_goal_version`, dangling `approved_goal_*`/`submitted_goal_*` references on `acp_assignments`/`acp_turns`/`request_cards`/`request_reviews`, non-empty/malformed `$.requests` in `epic_goal_versions`/`epic_goal_decisions`, pre-existing `legacy_request_epic_keys` before v35, or damaged JSON. When switching a pilot daemon whose database used epic goals or epic research, stop the old daemon, back up its data/token paths, and start from a fresh database (`--data-dir`). Clean or eligible unlinked v34/v35 databases upgrade cleanly to v36 (archiving any legacy unlinked `(request_id, project_id, epic_key)` values once into `legacy_request_epic_keys` and preserving byte-exact legacy `WorkRequestReceipt` replay); pre-v36 binaries fail closed against v36 databases, so rollback requires restoring a pre-upgrade backup with the matching older binaries.
- **Preserved native research executor (`internal/app/research.go`, `research_policy.go`, `internal/acp/research*`, `internal/worktree/research.go`):** The read-only native research executor and `research` / `research_profiles` configuration validation remain in the core, but **ordinary requests never auto-invoke research**.

#### Configure research in the private project profile

Native (`mode: "native"` or omitted `mode` with `trusted_adapter: true`) is the only supported research mode. Setting the removed `"mode": "landlock"` in `--acp-config` fails config loading with a migration error directing the owner to configure a trusted `native` research profile or omit `research`. To declare a native research profile in `--acp-config` (inline under `projects.<project-id>.research` or via `research_profiles` for `artelctl init` / `projects attach`), keep the existing coordinator and developer profiles for ordinary work and supply a canonical private `HOME` outside the project, daemon state, and all other profile homes:

```json
{
  "research": {
    "trusted_adapter": true,
    "profile": {
      "command": ["/opt/artel-adapters/codex-acp"],
      "home": "/home/artel-private/research-home",
      "model": "YOUR_ACP_MODEL"
    },
    "sandbox_option": {"id": "mode", "value": "permission-profile:artel-research"},
    "policy_file": "/home/artel-private/research-home/.codex/config.toml"
  }
}
```

Set the research `HOME` and its `.codex` directory to mode `0700` and the policy file to `0600` (single hard link, non-secret settings only):

```toml
default_permissions = "artel-research"
approval_policy = "never"

[permissions.artel-research.filesystem]
":minimal" = "read"
":workspace_roots" = "read"

[permissions.artel-research.network]
enabled = false

[projects."/absolute/path/to/the/main/checkout"]
trust_level = "untrusted"
```

Use the main checkout's absolute path in the `projects` entry so the repository's `.codex/config.toml` cannot override approved behavior in detached research worktrees. Native research requires Linux process supervision (`PR_SET_CHILD_SUBREAPER` and `/proc/thread-self/children`), validates launch commands in its fixed `PATH` (`/usr/local/bin:/usr/bin:/bin`, omitting `dirname(artelctl)` and rejecting `GIT_*` overrides), runs in a temporary detached worktree with external Git filters rejected before checkout, verifies clean Git state after confirmed descendant reaping, and attempts cleanup on every outcome (if project-lock contention exceeds the 15s wait budget, removal is deferred asynchronously while `Run` returns `worktree.ErrResearchCleanupFailed` and withholds the result). See [Safe isolated research turn](architecture/epic-research.md) for the full internal contract and trust boundaries.

### Epic decision channel between requests of one epic (Epic 15)

Historical note: the epic decision channel (`artelctl requests epic-channel`, `epic-publish`, `epic-ack`, `--epic-key`, `/acp/v1/requests/{request}/epic-channel*`, and the corresponding ACP prompt instructions) was removed as Artel moved to a request-first model without epics. Addressed coordination within a request uses the request channel (`requests message` / `requests channel`). See [completed Epic 15 history](plans/completed/README.md#15-канал-решений-эпика) and [the request-first removal plan](plans/completed/20261224-request-first.md).

### Versioned shared request plan (Epic 14)

A work request may optionally record immutable, versioned snapshots of its agreed plan in SQLite (`request_plan_versions`, schema v27) so the coordinator and assigned developers can inspect the current plan and deterministic diff across edits and session switches. Plan versions are strictly voluntary—requests that never save a plan continue through `start → add-card → move → close` unchanged.

HTTP routes (documented in `api/openapi.yaml`):

- `GET /acp/v1/requests/{request}/plan` (optional `?version=N` with integer `N >= 1`; omit for latest): returns `RequestPlanView` (`{request_id, current, previous?, diff?}`). When no plan version has been saved yet, `current` is `null` and `previous`/`diff` are omitted. Readable by the owner (`--token-file`), the request coordinator, and assigned card developers of the same request.
- `POST /acp/v1/requests/{request}/plan` (requires canonical `Idempotency-Key`, no query parameters): accepts `{expected_version, text, card_ids}` (`expected_version` is required and `0` for the first version, `text` is non-blank UTF-8 up to 16384 bytes, `card_ids` is 1..100 unique card UUIDs of the same request). Writable only by the request `coordinator` while the request is `in_progress` and has no active review. Returns `HTTP 200` with immutable `RequestPlanVersion` (or the original receipt on idempotent replay) and `HTTP 409` with `{code: "conflict", message: "plan version conflict", current_version: N}` (including `current_version: 0`) on optimistic concurrency mismatch without losing saved versions.

Isolated CLI example (using temporary `ARTEL_ENDPOINT`, coordinator/developer `--agent-file` grants, or owner `--token-file`):

```sh
# Before any plan is saved, reading returns current: null.
"$ARTELCTL" requests plan --endpoint "$ARTEL_ENDPOINT" --agent-file "$COORD_GRANT"

# Coordinator saves v1 after creating cards (expected_version=0 for the first version).
# Keep --request-id to safely retry an unknown outcome with the same payload.
PLAN_KEY="$(uuidgen | tr '[:upper:]' '[:lower:]')"
"$ARTELCTL" requests save-plan --endpoint "$ARTEL_ENDPOINT" --agent-file "$COORD_GRANT" \
  --request-id "$PLAN_KEY" \
  --expected-version 0 \
  --text "Stage 1: implement card 1, then card 2." \
  --card "$CARD_1" --card "$CARD_2"

# After card/dependency updates (e.g. approve-card or add-card), coordinator saves v2.
"$ARTELCTL" requests save-plan --endpoint "$ARTEL_ENDPOINT" --agent-file "$COORD_GRANT" \
  --expected-version 1 \
  --text "Stage 2: decouple card 2, integrate in card 3." \
  --card "$CARD_2" --card "$CARD_3"

# A stale write (--expected-version 1 when current_version is 2) fails with
# exit code 1 and safe stderr diagnostic: plan version conflict (HTTP 409; current_version=2)
# without altering saved versions.

# After a session switch or daemon restart, both coordinator and developer (and owner)
# read the current v2, immutable v1 snapshot, and deterministic diff:
"$ARTELCTL" requests plan --endpoint "$ARTEL_ENDPOINT" --agent-file "$DEV_GRANT"
"$ARTELCTL" requests plan --endpoint "$ARTEL_ENDPOINT" --agent-file "$DEV_GRANT" --version 1
"$ARTELCTL" requests plan --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN" --request "$REQUEST"
```

Boundaries and invariants:

- **Authority and isolation:** Only the request `coordinator` may call `save-plan` (`HTTP 403` for developers and owner). Access to another request's `/plan` endpoint using a foreign request grant is rejected (`HTTP 401`), and referencing a foreign card UUID in `card_ids` is rejected (`HTTP 404`). Static coordinator/developer grants are accepted; when an ACP turn grant carries `X-Artel-Claim`, the claim must be active (`phase='running'`) for both reads and writes (including idempotency replay; stale claims fail with `HTTP 401`).
- **Frozen snapshots and developer privacy:** `SaveRequestPlan` snapshots only `{card_id, depends_on}` inside the same SQLite transaction. Later `approve-card` or `move` changes never mutate earlier plan versions, and `requests plan` never reads or exposes private fields of other cards (`title`, `state`, `consultation`, `revision`, `version`, or transitions).
- **Zero workflow side effects:** Saving a plan never approves pending consultation cards, never starts development, never emits transitions/events, never wakes ACP participants, and never completes a handoff.
- **ACP role instructions:** Both ACP role prompts (`internal/app/acp.go`) document `requests plan` / `plan --version N`, voluntary usage, and zero-approval boundaries; only the coordinator prompt documents `save-plan --expected-version` and conflict reconciliation (and honors any active planning skill `on_missing=block` stop rule). No TUI screens, automatic prompt injection, new channels, or profile schema changes are added.

### Pre-close required acceptance checks (`requests checks`, `run-checks`, `waive-check`)

Projects and requests can pin structural pre-close verification criteria (`version`, unique check `id`, `kind` in `artifact | integration | browser`, allowed evidence `source: "trusted_verifier"`, and named `profile` ID referencing owner-configured `projects.<id>.delivery_checks`) so `requests close` cannot record `done`, `close_done`, or `request_completed` when mandatory checks were skipped, failed, unavailable, or ran on a stale revision:

- **Policy and pinning:** Set baseline checks on a project (`acceptance_checks` in `POST /v1/projects` / `PATCH /v1/projects/{id}`) and/or add per-request checks at creation (`artelctl requests create ... --check ID:KIND:PROFILE`). The server enforces project baseline checks and rejects attempts to weaken them; autonomous agents cannot edit criteria or grant waivers. Requests without assigned criteria continue closing normally under existing rules without rewriting historical records.
- **External trusted verifier & optional `bwrap` isolation:** Before queuing checks, the project must have an active ACP worker (`arteld --acp-config ...`) and configured `delivery_checks` verifier profile(s) matching every required check profile (otherwise `run-checks` fails closed with `HTTP 409` before queuing). Once cards are ready, the coordinator or owner runs `artelctl requests run-checks --request UUID --revision SHA` (passing `--card-version ID@V` for every card on multi-card requests; or MCP `artel_run_checks`) and releases the turn. `arteld` pins a configuration digest of each resolved verifier at admission, exports an exact raw Git tree snapshot via streaming `git --no-replace-objects ls-tree -r -z` and `cat-file --batch` (immune to `.gitattributes` `export-ignore`/`export-subst`, smudge filters, and replace refs; without `.git`, rejecting duplicate/conflicting paths, submodules/gitlinks, dangling symlinks, and any symlink chain resolving outside the snapshot before installing any symlinks), enforces mandatory `prlimit` CPU/memory/file/FD limits fail-closed with a dedicated `execve` launch-status helper (distinguishing wrapper/exec setup failures as `unavailable` from genuine verifier exit codes), prepares private ephemeral `HOME`, `TMPDIR`, and `ARTEL_CHECK_TMPDB_DIR` directories with a stripped token-free environment (never running arbitrary agent shell strings and never copying raw stdout/stderr into channel/outcomes), and invokes the owner-configured profile binary by ID. By default (`"isolation": "external"` or omitted, per owner preference for autonomous external verifiers), `arteld` delegates host filesystem/network isolation to the owner-pinned external verifier (so it can drive real browsers, databases, or containers autonomously); setting `"isolation": "bwrap"` on a check profile adds an `arteld`-enforced empty-root Linux `bwrap --unshare-all` sandbox (minimal read-only runtime allowlist, private in-sandbox loopback, zero external routes, no host sockets/Docker socket, fail-closed `unavailable` without host fallback; `delivery-groups verify` rejects `"isolation": "bwrap"` profiles fail-closed rather than running them on the host). Missing or drifted profiles always fail closed as `unavailable` (never `passed`).
- **Invalidation, recovery, pagination, and explicit owner waivers:** Submitting a new SHA invalidates prior check runs and waivers (`stale_revision`); starting a new attempt supersedes earlier runs and pending acceptance notifications/callbacks/reactions (even on the same SHA) with claim fencing against late completions. On daemon restart, `RecoverAcceptanceChecks` records any in-flight `running` check as `interrupted` immediately (never `passed`, blocking close unless covered by a matching owner waiver), and once no sibling checks in the group remain queued or running, evaluates effective unwaived outcomes and emits a deduplicated `work_blocked` (`block_source: "acceptance_check"`) event/notification/callback/reaction if an unwaived failure remains. `requests checks` / `artel_checks` returns bounded current outcomes plus independently paginated run history (`--after`, `--limit`, cursor `runs_next_after`) and waiver history (`--waivers-after`, `--waivers-limit`, cursor `waivers_next_after`), optional `--revision`, and filters `runs[].cards` to the caller's own card for developer credentials. The owner alone may record an audited exception via `artelctl requests waive-check --request UUID --check ID --criteria-version N --revision SHA --scope TEXT --reason TEXT`; waivers apply only to that exact `(criteria_version, check_id, revision)` and are always reported as `waived` / `checks_waived`, never as `passed`.
- **Separated progress statuses (`progress`):** `requests show`, `list`, `result`, `checks`, `chain`, `--format text`, and `arteltui` expose a single canonical `progress` projection separating `cards_acceptance` (`no_cards | in_progress | all_accepted`), `verification_readiness` (`not_required | not_ready_for_checks | ready_for_checks | checks_running | checks_failed | environment_unavailable | checks_satisfied`), `environment_status` (`available | unavailable`), and `result_readiness` (`not_ready | awaiting_verification | environment_unavailable | ready_to_close | ready | closed_external`).

### Follow-up requests from verified `result.revision` (`requests follow-up`, `requests chain`)

To continue work after a completed (`done`) request without losing history or drifting onto an unrelated `HEAD`, the owner creates a linked follow-up request:

- `artelctl requests follow-up --request PARENT_UUID --goal TEXT [--note TEXT]... [--check ID:KIND:PROFILE]...` (`POST /acp/v1/requests/{request}/follow-up`, owner-only, `Idempotency-Key` required): verifies in Git under the per-project lock that `parent.result.revision` exists and descends from the parent base (even if the parent's worktree directory was already cleaned), pins `pinned_base_revision = parent.result.revision` durably in `request_continuations` so `start`/ACP always branches strictly from `parent.result.revision` (never falling back to `HEAD`), preserves parent history untouched, carries `project baseline ∪ parent acceptance_criteria` with all waivers cleared (`carried_unmet_checks` lists previously waived check IDs; `carried_notes` collects waiver reasons, parent verification, review remarks, and owner notes), explicitly pins all 4 remote delivery permissions (`publish_branch`, `create_pull_request`, `merge_target_branch`, `release`) to `false`, and returns a live permission/availability `team_suggestion`.
- `artelctl requests chain --request UUID` (`GET /acp/v1/requests/{request}/chain`, owner-only): returns the ordered continuation lineage, per-request `local_diff` (`base..head`), combined delivery `combined_diff` (`root.base..head`), and live `team_suggestion`.

### Optional Request plan approval (`--require-plan-approval`, schema v41)

By default `artelctl requests create` keeps full autonomy without stopping for pre-implementation approval. To require an explicit owner plan approval on a specific request before any implementation starts:

- Pass `--require-plan-approval` on `artelctl requests create` (`require_plan_approval: true` on `POST /acp/v1/requests`). Until the owner approves a proposal version, `arteld` enforces a fail-closed write barrier (`HTTP 409`) on `start`, `add-card`, `move`, `close`, `save-plan`, `approve-card`, workspace pinning, and coordinator ACP scheduling.
- `arteld` schedules a read-only research turn (`background_operations` `kind: "request_research"`) strictly through the project's trusted `native` `research` profile (`internal/app/research.go`, detached worktree + Linux process supervision + post-turn Git verification). If no active native `research` worker/profile is configured for the project, the request enters `plan_approval.status: "research_blocked"` (`block_reason_code: "research_profile_missing"`) immediately without falling back to an unisolated coordinator worktree; dispatch-time validation failures (for example a missing or unsafe on-disk policy file, invalid private HOME, or repository boundary mismatch) fail closed into `research_blocked` with specific safe codes such as `research_policy_invalid`, `research_profile_invalid`, or `research_repo_unready`.
- Read proposals with `artelctl requests proposals --request UUID [--latest | --version N] [--format json|text]` (`GET /acp/v1/requests/{request}/proposals`, owner or request participant).
- Record an explicit owner decision with `artelctl requests plan-decision --request UUID --expected-version N --decision approve|revise|reject [--note TEXT] [--request-id UUID]` (`POST /acp/v1/requests/{request}/plan-decision`, strictly owner-only; `save-plan`, `approve-card`, and `answer` never approve a request plan):
  - `approve`: unlocks implementation and wakes the coordinator with the approved proposal text and base revision appended to its prompt. Technical card reordering (`save-plan`/`add-card`) within the agreed outcome requires no new owner approval.
  - `revise`: requires `--note`, queues a fresh read-only research proposal (`v+1`) carrying the previous proposal and owner note (requires an active configured native `research` profile; returns `HTTP 409` otherwise).
  - `reject`: requires `--note`, terminates the request cleanly (`state: "rejected"`), removes it from open queues/WIP/backlog without counting it as completed, and atomically cancels any linked open `flow_unit` on that latest attempt (including one shared via `--flow-previous-request`, while preserving already-cancelled or delivered flow units). When a request is in `research_blocked` state (for example when no native `research` profile is configured or a revision failed), the owner may also reject it directly at its current proposal version (`--expected-version 0` when no proposal exists yet, or `--expected-version N` without modifying prior proposals) so it never blocks project attachment.
- Recover a blocked research attempt after fixing the `research` profile or after a daemon restart with `artelctl requests research-retry --request UUID [--note TEXT]` (`POST /acp/v1/requests/{request}/research-retry`, owner-only; returns `HTTP 409` if no active native `research` profile is configured).
- Reopen plan approval when the agreed outcome changes after initial approval with `artelctl requests plan-reapproval --request UUID --note TEXT` (`POST /acp/v1/requests/{request}/plan-reapproval`, owner-only; fails closed `HTTP 409` while any ACP turn, review, acceptance check, or research run is active, or when no active native `research` profile is configured).

### Non-executing preflight and confirmed merged-worktree cleanup (`projects preflight`, `projects worktrees`)

- `artelctl projects preflight --project UUID [--check PROFILE]...` (`GET /v1/projects/{id}/preflight`, owner-only; exit `0` when `ready=true`, `3` when `ready=false`): checks executor role `required_tools` inside `RoleLaunchPATH`, trusted verifier `delivery_checks` executables, `prlimit`/`bwrap`, `required_tools` (inside `TrustedSystemPATH` for `external` or `/usr/bin:/bin` + mounted roots for `bwrap`), `required_paths` inside the project root, and coverage of project `acceptance_checks` without invoking models, `--version` commands, or mutating host state. `projects readiness` also includes `checks.verifier`.
- `artelctl projects worktrees cleanup-preview --project UUID --target-branch BRANCH [--request UUID]...` (`GET /v1/projects/{id}/worktrees/cleanup-preview`) and `artelctl projects worktrees cleanup --project UUID --target-branch BRANCH --preview-digest DIGEST --confirm [--request UUID]... [--request-id UUID]` (`POST /v1/projects/{id}/worktrees/cleanup`, owner-only): previews and removes **only** clean, unused `done` worktree directories proven merged into local `refs/heads/<target_branch>` (`merge-base --is-ancestor`, rejecting dirty, untracked, ignored files, locked worktrees, active executions/reviews/checks/delivery groups, or `HEAD != result.revision`), re-verifies the `preview_digest` under the per-project lock before deleting without `--force`, transitions `request_workspaces.state` via `cleaning → cleaned`, and **preserves** the local branch `artel/request/<id>` so history, follow-ups, and chain diffs remain intact.

### Task Merge Train (`merge-train`, schema v42)

Epic 23 adds a sequential per-`(repo_queue_key, target_branch)` MR queue for individual tasks (`1 Request = 1 MR`) with automatic re-assembly and full re-verification when the target base shifts (never carrying over verdicts by `patch-id`). All merge train HTTP endpoints and `artelctl merge-train` subcommands are strictly **owner-only** (`--token-file`; agent grants are rejected with `HTTP 401`).

- **Default production boundary and prerequisites:** `arteld` keeps external delivery disabled by default (`target == nil`, `runtime_external_delivery_enabled: false`, `runtime_delivery_scope: "local_verified_git_revision"`). Start `arteld` with `--acp-config` and configure a trusted project `delivery_checks` profile (see [Trusted local checks for assembled delivery groups](#trusted-local-checks-for-assembled-delivery-groups-delivery-groups-verify)) so the background merge-train worker runs and executes local verification; without `--acp-config` the worker does not start, and without `delivery_checks` verification fails closed with `check_unavailable`. When a queued task passes local verification on `artel/mr/<item-id>`, it settles in `awaiting_manual_merge` (`wait_reason: "external_delivery_disabled"`) without pushing or mutating the owner's local `main` branch or dirty working tree. External target execution (including atomic CAS merge rejection on mid-merge base drift `A → B` and crash reconciliation) runs through the `app.MergeTrainTarget` interface and is verified end-to-end against temporary local bare Git remotes in automated tests.
- **CLI subcommands (`artelctl merge-train`):**
  - `artelctl merge-train enqueue --project UUID --request UUID [--target-branch main] [--depends-on ITEM_UUID]... [--final-check-profile NAME] [--approval-version N] [--request-id UUID]`
  - `artelctl merge-train enqueue --project UUID --group GROUP_UUID [--final-check-profile NAME] [--approval-version N] [--request-id UUID]` (enqueues every unit of a `separate_prs` `DeliveryGroup` using the group's target branch and unit dependency order, with cross-task final check + interaction `revmux` on the last task; `--target-branch` and `--depends-on` are rejected with `--group`)
  - `artelctl merge-train list [--project UUID] [--target-branch BRANCH] [--format json|text]`
  - `artelctl merge-train show --item UUID [--format json|text]`
  - `artelctl merge-train attach-fix --item UUID --request UUID --expected-version N [--request-id UUID]` (attaches a fix request to the **same** MR identity and clears prior verdicts)
  - `artelctl merge-train decide --item UUID --action reopen_mr|cancel --expected-version N --reason TEXT [--request-id UUID]`
  - `artelctl merge-train approval --item UUID --expected-version N --approval-version N [--reason TEXT] [--request-id UUID]` (invalidates current candidate on approval-version bump)
  - `artelctl merge-train reconcile --item UUID [--request-id UUID]` / `artelctl merge-train resolve --item UUID --intent UUID --expected-version N --resolution confirm_succeeded|confirm_not_applied --reason TEXT [--merged-revision SHA] [--mr-id ID] [--mr-iid IID] [--mr-url URL] [--external-ref REF] [--request-id UUID]`
  - `artelctl merge-train cancel --item UUID --expected-version N --reason TEXT [--request-id UUID]`

### Trusted local checks for assembled delivery groups (`delivery-groups verify`)

To run a short owner-defined verification command against an already prepared `single_pr` (or other assembled) delivery unit via `artelctl delivery-groups verify`, add an optional `delivery_checks` block under `projects.<project-id>` in the private `0600` `--acp-config` file outside the checked repository:

```json
"delivery_checks": {
  "default": "smoke",
  "timeout_seconds": 30,
  "checks": {
    "smoke": {
      "command": ["/abs/path/outside/repo/smoke.sh"]
    }
  }
}
```

- **ACP config requirements and effect:** `delivery_checks` lives inside the existing private `--acp-config` file (owner-owned `0600` regular file in a `0700` directory without symlinks). All existing ACP requirements still apply: `artelctl` and valid `coordinator` / `developer` profiles remain required for each declared project, and starting `arteld` with `--acp-config` starts the ACP worker loop for any ready requests in configured projects. Without `--acp-config` (or when a project omits `delivery_checks`), `artelctl delivery-groups verify` keeps its fail-closed `HTTP 409 conflict` behavior and launches nothing; external delivery (`deliver`) remains disabled (`HTTP 409`/`403`).
- **Isolated execution and integrity checks:** `arteld` executes the verified, symlink-resolved path of `checks[default].command[0]` directly (no shell, no process-dependent `/proc` or `/dev/fd` magic links, no caller-supplied arguments or client success flags) under a subreaper supervisor in an ephemeral detached checkout of `assembled_revision`, using fresh absolute private `0700` `HOME` and `TMPDIR` directories and a fixed minimal `PATH` (`/usr/local/bin:/usr/bin:/bin`) with no owner environment variables or credentials. The executable (and any symlink target) must reside outside the checked repository, its `git-common-dir`, linked worktrees, and the detached verification checkout. Projects without a configured check fail closed (`HTTP 409`) before Git verification or checkout creation. Trusted read-only `git` verifies that `HEAD` is detached and matches `assembled_revision` both before and after execution; switching `HEAD` (even to `base_revision` with exit `0`) fails closed (`HTTP 409`). Raw `stdout`/`stderr` is discarded and never stored in `checks_summary`.
- **Duration limit and outcomes:** `timeout_seconds` applies to the whole block and defaults to `30` (allowed range `1..600`; synchronous `delivery-groups verify` scales its request budget via `DeliveryGroupVerifyTimeout` = `690s`, while asynchronous `candidate_check` and `acceptance_checks` run in background slots). When the check exceeds its timeout, the supervisor terminates and reaps the process tree and `arteld` returns `HTTP 504` (`timeout`, unknown outcome—never recorded as passing). On client cancellation or disconnect, the supervisor likewise stops the process tree and never records a passing check, while an HTTP response is not guaranteed; if descendant termination/reaping exceeds the bounded supervisor wait (`ErrCleanupPending`) or the client disconnects early, descendant cleanup may continue in the background after the response. Normal exit `0` saves `checks_passed: true` for the exact `(base_revision, assembled_revision)` pair; normal nonzero exit saves `checks_passed: false` (`HTTP 200`) and prevents acceptance; launch errors, external signals, or config/integrity rejections fail without recording a passing check. To replay a committed receipt without re-running the command (including if `delivery_checks` is later removed), repeat `verify` with the original `--group`, `--unit`, `--expected-version`, and `--request-id` (reusing `--request-id` with changed inputs returns `HTTP 409`).
- **Check pass vs. final acceptance:** Passing `delivery-groups verify` records `checks_passed: true` only. The absence of a delivery-unit `reviewRunner` blocks readiness (`awaiting_verification`, `verification.satisfied: false`) **only** when mandatory review applies (`review_required: true`), in which case `review_passed` remains `false` and the unit cannot be accepted or delivered; for projects with `review_required: false`, a passing check satisfies verification (`verification.satisfied: true`, `readiness_state: "ready"`).

Isolated owner invocation against a prepared `single_pr` unit (using `ARTEL_TMP`, `ARTELCTL`, `ARTEL_TOKEN`, `ARTEL_ENDPOINT`, `ACP_CONFIG`, `PROJECT`, `REQ_A`, and `REQ_B` from a disposable temporary instance where `$ACP_CONFIG` already contains valid `coordinator` and `developer` profiles):

```sh
# 1. Place the trusted check executable outside the checked repository
mkdir -m 700 "$ARTEL_TMP/checks"
cat <<'EOF' > "$ARTEL_TMP/checks/smoke.sh"
#!/bin/sh
set -eu
git rev-parse --verify HEAD >/dev/null
EOF
chmod 700 "$ARTEL_TMP/checks/smoke.sh"

# 2. Wire the exact smoke.sh path into projects.<PROJECT>.delivery_checks while preserving
#    existing ACP profiles and 0600 file permissions on $ACP_CONFIG
(
  umask 077
  jq --arg project "$PROJECT" --arg script "$ARTEL_TMP/checks/smoke.sh" \
    '.projects[$project].delivery_checks = {default: "smoke", timeout_seconds: 30, checks: {smoke: {command: [$script]}}}' \
    "$ACP_CONFIG" > "$ACP_CONFIG.tmp" && mv "$ACP_CONFIG.tmp" "$ACP_CONFIG"
)

# 3. Stop Shell 1 arteld, restart it with --listen 127.0.0.1:0 --acp-config "$ACP_CONFIG",
#    and update ARTEL_ENDPOINT in Shell 2 to the newly printed ephemeral port:
#    export ARTEL_ENDPOINT="http://127.0.0.1:<NEW_PORT>"

# 4. Create, prepare, and verify the assembled single_pr unit (no client success flags)
GROUP=$("$ARTELCTL" delivery-groups create --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN" \
  --project "$PROJECT" --selection request_list --mode single_pr \
  --request "$REQ_A" --request "$REQ_B" | jq -r .group.id)
PREP=$("$ARTELCTL" delivery-groups prepare --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN" \
  --group "$GROUP")
UNIT=$(printf '%s\n' "$PREP" | jq -r '.group.units[0].unit.id')
VER=$(printf '%s\n' "$PREP" | jq -r '.group.units[0].unit.version')
"$ARTELCTL" delivery-groups verify --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN" \
  --group "$GROUP" --unit "$UNIT" --expected-version "$VER" | \
  jq '{readiness: .readiness_state, review_required, verification}'
```

### Request events, SSE watch, and external notifications (`agterm`)

Owner-only event streaming and external notify-only alerts allow the request initiator to close a local overlay and still receive passive alerts for owner decisions, work blocks, and completion without polling request state or injecting input into any AI session. All endpoints and commands below require the owner token (`--token-file`); assignment credentials (`--agent-file` / `ARTEL_REQUEST_CREDENTIAL_FILE`) are rejected or ignored, and manual Pi observation and delivery (`artelctl observer`, `artelctl delivery`) remain separate.

#### Event replay and live SSE (`requests events`, `requests watch`)

`GET /acp/v1/events` and `GET /acp/v1/stream` emit durable, privacy-safe lifecycle events (`decision_requested`, `decision_answered`, `work_blocked`, `review_candidate_ready`, `request_completed`, `request_closed_external`, `card_done`) scoped by the daemon's `instance_id`. Payloads carry only typed identifiers and state metadata (never question prose, options, channel dialogue, secrets, or tool output); fetch details separately with owner credentials via `requests decisions`, `requests review`, `requests review-budget`, `requests result`, `requests channel`, or `notifications details`.

```sh
requests events --request "$REQUEST" --after 0 --limit 100
"$ARTELCTL" requests watch --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN" \
  --request "$REQUEST" --cursor-file "$ARTEL_TMP/private/watch.cursor.json"
```

Both commands accept `--request`, `--project`, `--instance-id`, and `--after`. `requests watch` writes NDJSON lines, deduplicates by `event_id`, reconnects across temporary disconnections, and atomically updates the `0600` `--cursor-file` bound to `instance_id` and active filters after each printed line (returning exit code `1` on cursor filter mismatch or `reset_required` when the database instance changes or a cursor is ahead of the log).

To wait for one event in an active session, use both `--request` and `--cursor-file` with `--until attention`. Use a separate absolute cursor path in a private directory for each subscription. Keep the same path for subsequent calls on that request.

```sh
"$ARTELCTL" requests watch --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN" \
  --request "$REQUEST" --until attention \
  --cursor-file "$ARTEL_TMP/private/attention-$REQUEST.json"
```

- The command prints one JSON line for the next `decision_requested`, `work_blocked`, `review_candidate_ready`, or `request_completed` event. It advances the cursor past `card_done`, `decision_answered` and `request_closed_external` without printing them. Before acting, read the current decision, `requests review-budget`, channel, or result using owner credentials. The command cannot wake an inactive conversation.
- Exit 0 confirms output and cursor persistence. Exit 1 covers cancellation before a match (including SIGINT or SIGTERM), cursor errors and output failures. Invalid flags return 2. Without `--until`, the subscription streams continuously and a normal cancellation returns 0.
- If stdout succeeds but saving the cursor fails, the same event can appear again. Deduplicate by `(instance_id, event_id)`. Both modes hold a private advisory lock beside the cursor from before loading it until exit. A second watch on that path fails. Leave the lock file in place, even between invocations.

**Initiator delivery confirmation (`request_event_deliveries`, schema v47):** Recording an internal `work_blocked` event in `arteld` does not prove external delivery to the owner (for example to Telegram through an external initiator such as Leadmes). Initiators can filter `requests watch` with `--kind work_blocked` and `--consumer <NAME>` (deduplicating already-confirmed `(instance_id, event_id)` keys across reconnects and parallel projects), reconcile unconfirmed events with `GET /acp/v1/events/deliveries` (`artelctl requests event-deliveries --consumer <NAME> --kind work_blocked --state unconfirmed`), and record idempotent external delivery confirmation separately via `POST /acp/v1/events/{event}/confirm-delivery` (`artelctl requests confirm-event-delivery --consumer <NAME> --event <EVENT_UUID> --instance-id <INSTANCE_UUID> --delivery-ref <REF>`). Repeated blocks after resuming a request receive a new `event_id` and remain `unconfirmed` until confirmed independently.

#### First-run passive `agterm` notify-only setup, detail lookup, and confirmation

The core event model, binding state machine, delivery receiver, and metrics are client-agnostic; `agterm` is the first pluggable passive notification adapter. Run `notifications receive` in the local environment that can reach the target `agterm` control socket (same local OS user, `--agterm-bin` or `PATH`, optional explicit `--agterm-socket`), using the owner `--endpoint`, `--token-file`, and a private `0600` `--cursor-file`, after explicitly binding the request via `notifications bind --client agterm --session <AGTERM_SESSION_UUID>`.

- `--session` requires a full 36-character canonical `agterm` session UUID (case-insensitive, stored lowercase). Relative selectors such as `active`, short ID prefixes, and automatic selection from `AGTERM_SESSION_ID` are rejected.
- Legacy `"codex"` bindings and notification records from pre-v16 pilot databases are rejected before delivery (never treated as `agterm` and never auto-resent); rebind to `agterm` (superseding unstarted `pending` items) or resolve/dismiss legacy records explicitly.

1. **Bind an open (or already-closed) request explicitly to a full `agterm` session UUID**:

```sh
NOTIF_JSON=$("$ARTELCTL" notifications bind \
  --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN" \
  --request "$REQUEST" --client agterm --session "$AGTERM_SESSION_UUID")
```

Use `notifications binding --request "$REQUEST"` to inspect the current binding, `notifications bind ... --expected-version N` to rebind cleanly to another `agterm` session UUID (which supersedes unstarted `pending` items without redirecting `delivering`, `unknown`, `queued`, `confirmed`, or `dismissed` items), and `notifications unbind --request "$REQUEST" --expected-version N` to revoke it. Late binding atomically materializes open decisions or active blocks for open requests, or `request_completed` for requests in `done`, without recreating answered, cleared, or already-recorded items. Requests in `closed_external` produce no late-binding notification.

2. **Run the long-lived passive receiver in a separate process/shell**:

```sh
"$ARTELCTL" notifications receive \
  --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN" \
  --cursor-file "$ARTEL_TMP/private/notify.cursor.json" \
  --client agterm --agterm-bin "$(command -v agtermctl)" --notify-timeout 15s --retry-interval 5s
```

`notifications receive` also accepts `--agterm-socket <PATH>`, optional `--request` and `--project` filters, and an optional `--receiver-id` diagnostic label recorded on delivery attempts. It listens to `/acp/v1/stream` and reconciles all pages of `pending` active-binding notifications on startup, reconnect, relevant events, and `--retry-interval` (catching late bindings, retries, and manual resolutions without polling `/acp/v1/requests`). Each receiver process runs up to 4 concurrent workers across distinct sessions, while `arteld` enforces global `(client, session_id)` serialization across all requests (including after binding revocation/rebind or source obsolescence) for both active `delivering` attempts and unresolved `unknown` (`daemon_restart`) records until explicit owner resolution: `claim` returns HTTP `409` (`code="conflict"`, `blocking_notification_id` without disclosing other-request prose) and leaves `pending` unchanged. On persistent session reservation conflicts — including when `receive` is filtered to a single `--request` or `--project` — `receive` keeps backing off without auto-interrupting or auto-resolving the blocker and emits one deduplicated `session_blocked` NDJSON event carrying `blocking_notification_id` and `artelctl notifications show --notification <BLOCKING_ID>` (updating only if the blocker changes and clearing once released), while distinct sessions proceed independently. Unsupported legacy bindings emit one deduplicated `unsupported_client` NDJSON event without claiming or invoking any adapter.

If the receiver loses a claim response before calling the adapter, it retries the same claim with its original idempotency key and backoff. The daemon can replay the committed receipt even after the notification leaves the pending list. The receiver checks the attempt, binding and question again before sending. This recovery applies while the receiver is running. After a receiver crash, inspect unresolved attempts before authorizing a retry.

3. **Inspect full details by notification ID, confirm seen/delivery, and answer**:

- From the opaque notification UUID delivered to `agterm`, read complete untruncated owner context (linked request metadata, exact decision question, every option verbatim, recommendation, block/completion metadata, and exact follow-up commands) via owner-only `notifications details` (structured JSON by default, `--format json`). For `request_completed` notifications, pass `--format text` to read the exact same stored owner summary, full verified SHA, branch/worktree path, and unpublished local-delivery notice as `requests result --format text` (re-readable across daemon restarts without calling any model). Calling `--format text` on `decision_requested` or `work_blocked` notifications exits with a diagnostic suggesting `--format json`:

```sh
"$ARTELCTL" notifications details \
  --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN" \
  --notification "$NOTIFICATION"
"$ARTELCTL" notifications details \
  --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN" \
  --notification "$NOTIFICATION" --format text
```

- `agtermctl notify` exit `0` only records `queued` (accepted by client, not owner-seen); explicitly confirm before answering with `notifications confirm --notification "$NOTIFICATION" --expected-version N` so `decision_delivery` captures both `time_to_confirmation` and `confirmation_to_answer` in `artelctl stats project|request` (documented in [Business Metrics Semantics](metrics.md)). Neither `agtermctl notify` exit `0` nor answering a decision populates `confirmed_at` automatically: a `queued` notification that stays unconfirmed at the end of the report window counts as `queued_unconfirmed`, whereas a late confirmation recorded after `answered_at` is classified under `answered_before_confirmation` (excluded from `confirmation_to_answer` to prevent negative durations).
- Answering via `requests answer --request "$REQUEST" --decision "$DECISION" --choice "$CHOICE"` resumes autonomous work and supersedes unstarted `pending` notifications.
- Isolated end-to-end verification (SSE disconnect/replay dedup, opaque signal and child env zero-leakage checks including owner summary/verification, legacy `codex` rejection and safe rebinding, `busy` backoff, `SIGKILL` during `delivering` and `daemon_restart` recovery, `ambiguous_exit` `unknown` recovery, `work_blocked`, answer-before-delivery, late bindings, `notifications details`, multi-card completion summary re-read after restart without models and exact text match with `requests result --format text`, `decision_delivery` metrics, and auth/manual-Pi isolation): `make test-notifications-e2e`.

#### Passive `agtermctl notify` boundaries and zero-leakage guarantees

- **Passive `notify_only` mode with opaque signals**: `notifications receive` invokes `<agterm-bin> notify <SIGNAL> --title Artel --target <CANONICAL_UUID> [--socket <SOCKET>]` directly without a shell, without `--window`, without terminal typing/input queueing, and without auto-resume. `<SIGNAL>` has the fixed opaque form `artel:<kind>:<notification_uuid>` — zero question text, options, recommendation, owner summary, verification prose, goals, stop reasons, file paths, or channel dialogue ever enter process arguments, OS banners, or public logs.
- **Minimal environment allowlist and silent child streams**: Only a strict minimal OS environment allowlist (`PATH`, `HOME`, `XDG_DATA_HOME`, `XDG_RUNTIME_DIR`, `TMPDIR`, `USER`, `LOGNAME`, `LANG`, `LC_ALL`, `LC_CTYPE`) is passed to `<agterm-bin>`; all `ARTEL_*`, all `AGTERM_*` (including `AGTERM_SESSION_ID` / `AGTERM_SOCKET`), and all other inherited variables are dropped. Child stdout and stderr are never leaked to NDJSON output or API errors.
- **Acceptance (`exit 0`) does not prove seen/display**: `agtermctl notify` exit `0` only confirms the local `agterm` control socket accepted the notification request (even if banners are disabled in settings); owner confirmation remains explicit via `notifications confirm` or `notifications resolve`.

#### Unavailability backoff, `unknown` outcomes, and recovery

- **Proven pre-notify non-delivery (`pending` backoff)**: A missing/unlaunchable `--agterm-bin` or invalid `--agterm-socket` (`client_unavailable`) or an empty-stdout, single-line anchored pre-notify refusal (`session_busy`, `session_closed`, `session_unavailable`, `temporary_error`, including `agtermctl` missing/stopped socket errors) returns the notification to `pending` with per-notification exponential backoff. Arbitrary stderr substrings or multi-line output are never treated as proof of non-delivery.
- **Uncertain outcomes (`unknown`) never auto-retry**: Timeouts (`timeout`), receiver interruption (`interrupted`), signaled/multi-line/unrecognized exits (`ambiguous_exit`), and daemon restarts while `delivering` (`daemon_restart`) move to `unknown` without blind retries. If `arteld` loses or rejects the attempt-outcome HTTP response after `agtermctl notify` ran, `receive` retries only `RecordAttempt` with the original `Idempotency-Key` and never re-invokes `agtermctl notify`.
- **Inspect and recover explicitly**: `notifications receive` surfaces in-flight `delivering` attempts owned by another process/run and `unknown` records (including those on revoked/replaced bindings) as deduplicated `recovery_required` NDJSON events. `GET /acp/v1/notifications/{notification}` and `notifications show` return bounded chronological attempt pages (`--attempts-after`, `--attempts-limit` `0..500`, default `100`, with `--attempts-limit 0` omitting attempt rows and `next_attempts_after` / `has_more_attempts` paging long retry histories within wire limits). Inspect state, attempt history, full owner details, and safe recovery commands with:

```sh
"$ARTELCTL" notifications list --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN" --request "$REQUEST"
"$ARTELCTL" notifications show --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN" --notification "$NOTIFICATION" --attempts-after 0 --attempts-limit 100
"$ARTELCTL" notifications details --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN" --notification "$NOTIFICATION"
"$ARTELCTL" notifications resolve --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN" \
  --notification "$NOTIFICATION" --action unknown --expected-version 2
```

When a notification is reported in `delivering` by another receiver or prior run — or in `unknown` after interruption or `daemon_restart` — or when a filtered receiver emits `session_blocked` pointing to a foreign `blocking_notification_id`, the original `artelctl notifications receive` process or its `agtermctl notify` child process may still be executing, and fencing or resolving does NOT stop a running process (if another healthy receiver is still delivering that blocker, wait for it to complete while `pending` retries automatically with backoff). **First confirm that the original `artelctl notifications receive` process and any `agtermctl notify` child for that attempt (or blocker inspected via `notifications show --notification <BLOCKING_ID>`) have exited** before running `resolve --action unknown`, before checking `agterm` session state, and before running `resolve --action pending` on either the same active binding or a rebound replacement binding. Next, inspect `agterm` session state and `notifications details`, refresh `notifications show`, and `resolve` to `queued`, `confirmed`, `dismissed`, or `pending` (which also releases any held `daemon_restart` session reservation). **Always verify that the notification was not already delivered before running `resolve --action pending`** (`--action pending` is rejected once the underlying source is inactive — for example, an answered decision, a cleared block, or a closed request for `decision_requested` / `work_blocked` — whereas an active `request_completed` notification on a closed request stays explicitly recoverable via `--action pending`; after unbind/rebind, first `bind` the active `agterm` session, confirm prior process exit and non-delivery, and then run `resolve --action pending` on the old `unknown` notification to supersede it and create one replacement on the active binding).

### Post-turn initiator callback receiver (Epic 4b)

Open the initiating Codex dialogue on the same App Server that the receiver will use. For example, connect the TUI with `codex --remote "unix://$CODEX_SOCKET"` and pass that socket to `artelctl callbacks receive`. A separate client running with `--no-daemon` can retain exclusive ownership of the thread even between turns. In that case `callbacks check` can read the thread as `notLoaded`, but `thread/resume` reports an active writer. Artel records `session_busy` and defers delivery before starting a turn. Wait for the owning client to release the thread before resuming it on the selected server.

To receive one concise Russian reply in the original dialogue **after** the initiator's turn has finished (for `decision_requested`, `work_blocked`, or `request_completed`) while keeping passive `agterm` `notify_only` alerts without terminal input, use the separate owner-only `artelctl callbacks` commands (`check`, `bind`, `binding`, `unbind`, `receive`, `list`, `show`, `details`, `ack`, `confirm-reply`, `resolve`). All `artelctl callbacks` subcommands and owner-mode `artelctl requests` commands resolve `--endpoint` / `--token-file` from flags or `ARTEL_ENDPOINT` / `ARTEL_TOKEN_FILE` (explicit flags take priority; fallback to local daemon discovery and the XDG token), while `--agent-file` and `ARTEL_REQUEST_CREDENTIAL_FILE` stay strictly isolated from owner env defaults, so verbatim commands from the fixed service payload and `callbacks details` target an isolated daemon without leaking paths or secrets into payloads. Client identity and conversation address validation/normalization share one registry across CLI, API/OpenAPI, store, receiver, and recovery (`domain.CallbackClientRegistry` and `callbacks.Registry`, with strict UUIDs preserved for Artel IDs and `codex`); the production registry currently enables only `codex` (a second non-UUID adapter is verified in tests only, while Claude Code and agy remain disabled until their full callback contracts are proven). The `codex` adapter (`--client codex --codex-socket <ABS_UNIX_SOCK>`) uses Codex App Server over Unix WebSocket (`initialize`, `thread/read(includeTurns:false)`, `thread/resume(excludeTurns:true)`, mandatory pre-send attempt/binding freshness re-check via `PreSendGuard`, and `turn/start` without permission overrides), checks support on connect (`callbacks check` exits `3` on any `supported=false`; `callbacks receive` exits `3` immediately on `unsupported_client` and stays running with backoff on temporary unavailability including `-32001` overload), sends only fixed minimal service metadata with canonical IDs, separates `accepted_at` / `processing_confirmed_at` / `replied_at` with timing intervals, persists events before advancing `--cursor-file`, rejects binding revoke/replacement (`409`) while `dispatching` (manual `resolve --action unknown` requires stopping the prior receiver first since it does not close a live socket; changing bindings supersedes unacknowledged `accepted` without auto-resending `unknown` or duplicating `processing`, and rejects `resolve --action accepted` on revoked bindings or obsolete sources so `unknown` stays safely resolvable), and halts auto-retry on `unknown` / `daemon_restart`. Run isolated fake acceptance with `make test-callbacks-e2e`. Full design, closed-pilot runbook, client registry, and Claude Code / agy gaps: [Initiator callback receiver](architecture/20261215-initiator-callback-receiver.md) · [Callback client registry and Claude Code / agy gaps](architecture/20261215-callback-client-adapters.md).

### Terminal-independent block reaction (Epic 4a)

Because passive `agterm` `notify_only` alerts (`queued`) do not prove that a blocked request was inspected, Epic 4a provides a separate, explicit opt-in block-reaction channel for recorded unresolved `work_blocked` events (`artelctl block-reactions`). It operates independently of any terminal (`agterm`), preserves `notifications` (`notify_only`) and manual Pi completely untouched, and uses strictly scoped per-binding credentials instead of owner credentials.

#### First-run setup and headless external agent

1. **Bind one explicit external recipient to one open request (owner-only)**:

```sh
BINDING_JSON=$("$ARTELCTL" block-reactions bind \
  --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN" \
  --request "$REQUEST" --recipient external-triage \
  --binding-token-file "$ARTEL_TMP/private/block-triage.token")
BINDING=$(printf '%s\n' "$BINDING_JSON" | python3 -c 'import json,sys; print(json.load(sys.stdin)["id"])')
```

`block-reactions bind` atomically publishes a dedicated domain-separated credential (`artel_br1_<64 lowercase hex>`, 32 random bytes with fixed prefix) into `--binding-token-file` (`0600` inside a `0700` no-symlink directory, refusing existing files unless `--request-id` is passed for an idempotent retry with a valid prefixed block-reaction token file, refusing the owner token path, and never overwriting or unlinking an already-published credential file), never prints the secret or its verifier to stdout/stderr, and sends only the SHA-256 `token_verifier` over the full prefixed token to `arteld`. Scoped block-reaction auth strictly enforces the `artel_br1_<64 lowercase hex>` format, so bare 64-hex tokens (owner, ACP participant grants, observer, and delivery) are always rejected with `401` even if their hash were registered. On a fresh bind it pre-checks owner auth, request existence, and duplicate active recipient before publishing a file; on a transient network error it preserves the file and prints the retry `--request-id`. Active unresolved `work_blocked` states on the request are materialized atomically on late bind; cleared or already-closed requests are not re-triggered. Inspect bindings with `block-reactions bindings --request "$REQUEST"` or `block-reactions binding --binding "$BINDING"`.

2. **Run the long-lived headless external agent (no terminal, no owner credential)**:

```sh
"$ARTELCTL" block-reactions agent \
  --endpoint "$ARTEL_ENDPOINT" \
  --binding "$BINDING" \
  --binding-token-file "$ARTEL_TMP/private/block-triage.token" \
  --cursor-file "$ARTEL_TMP/private/block-triage.cursor.json" \
  --handler-id external-triage \
  --retry-interval 5s --analyze-timeout 15s
```

`block-reactions agent` requires `--binding` and `--binding-token-file`; `--endpoint`, `--cursor-file`, `--handler-id`, `--retry-interval`, and `--analyze-timeout` are optional (it rejects `--token-file`, has no XDG owner-token default, and requires no TTY, `TERM`, or `AGTERM_*`). It subscribes to the binding-scoped SSE stream `GET /acp/v1/block-reaction-bindings/{binding}/stream` with `Last-Event-ID` and optional private `0600` cursor file bound to `(instance_id, binding_id)`, reconciles active reactions on startup, reconnect, and `--retry-interval`, and separates receipt (`ack`: `pending -> received`) from analysis (`start`: `received -> analyzing` + `DeterministicAnalyzer` + `attempts/{attempt}`). Before acknowledging or starting analysis it checks live `block_active` from the sanitized typed context endpoint (`/context`), skipping cleared blocks (`superseded`) and deduplicating SSE replays without extra calls. All NDJSON output is privacy-safe (identifiers, states, cause codes, and static recovery commands only).

Drain the agent's NDJSON stream while it runs. The CLI limits each write to piped stdout or stderr to two seconds. If writing `analysis_started` fails before analysis begins, the agent attempts to release the claim as a retryable failure and exits with an error. Check the stored attempt state before restarting a handler if the daemon was unreachable.

3. **Read status, attempt history, and the advisory recommendation (owner-only)**:

```sh
"$ARTELCTL" block-reactions list --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN" --request "$REQUEST"
"$ARTELCTL" block-reactions show --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN" --reaction "$REACTION"
"$ARTELCTL" block-reactions show --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN" --reaction "$REACTION" --format text
```

`block-reactions show` returns structured JSON by default (`--format json`, including bounded attempt pagination via `--attempts-after` / `--attempts-limit` and `recovery` guidance when `analyzing` or `unknown`) and a terminal-safe human-readable summary with `--format text` (classification, cause summary, recommended action, owner options, `evidence_refs`, `replacement_reaction_id` if replaced across a rebind, and explicit `Advisory only: true` notice). When an already-`recommended` block is later cleared, superseded by a newer review round, or closed, its recommendation and attempt history remain readable on unfiltered `list` and `show` with `superseded_at` and `superseded_reason` set, while `--active-only` excludes it.

4. **Recover stuck `analyzing` or `unknown` reactions, rebind across revocations, and revoke bindings (owner-only)**:

- On daemon restart while `analyzing` (`RecoverBlockReactions` -> `unknown`/`daemon_restart`) or on handler timeout/interruption (`unknown`), the agent never auto-retries blindly and emits one deduplicated `recovery_required` NDJSON event.
- If a binding is revoked while an attempt is `analyzing` or `unknown` (`superseded_reason=binding_revoked`), rebinding the same `(request_id, recipient_id)` does **not** automatically materialize a duplicate reaction for that block source while the prior reaction remains unresolved. Distinguish `binding_revoked` (the underlying block may still be active and eligible for replacement on a new active binding) from a cleared/superseded/closed block (`block_cleared`, `review_superseded`, `request_closed`, `source_inactive`, where only `--action dismissed` is allowed).
- First confirm the external `block-reactions agent` process for that attempt has exited, then read the current `reaction.version` from `block-reactions show` before each `resolve` call (for a first attempt, versions advance `pending` v1 -> `received` v2 -> `analyzing` v3 -> `unknown` v4 after fencing or restart):

```sh
# 1. Inspect current state and version (e.g. analyzing at v3, or unknown at v4 after daemon_restart):
VER=$("$ARTELCTL" block-reactions show --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN" \
  --reaction "$REACTION" | python3 -c 'import json,sys; print(json.load(sys.stdin)["reaction"]["version"])')

# 2. If the reaction is stuck in analyzing (v3+), fence it to unknown first (after confirming handler exit):
"$ARTELCTL" block-reactions resolve --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN" \
  --reaction "$REACTION" --action unknown --expected-version "$VER"

# 3. Refresh reaction.version (now v4 after fencing analyzing -> unknown), then choose ONE alternative:
VER=$("$ARTELCTL" block-reactions show --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN" \
  --reaction "$REACTION" | python3 -c 'import json,sys; print(json.load(sys.stdin)["reaction"]["version"])')

# Alternative A: explicitly authorize one new analysis attempt while the underlying block remains active.
# - On an active binding: transitions directly back to `received`.
# - On a revoked binding (`binding_revoked`): first bind a new active binding for the same (request, recipient),
#   then run `--action received` on the old unknown reaction — arteld marks the old reaction `superseded`,
#   populates `replacement_reaction_id`, and atomically creates one fresh `pending` reaction on the active binding.
# If the external agent was stopped before fencing (or you rebound to a new binding), start `artelctl block-reactions agent`
# so it picks up the `received` or replacement `pending` reaction:
"$ARTELCTL" block-reactions resolve --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN" \
  --reaction "$REACTION" --action received --expected-version "$VER"

# Alternative B (instead of A, and the only option when the underlying block was cleared/superseded/closed):
# dismiss this unknown reaction without re-running analysis:
"$ARTELCTL" block-reactions resolve --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN" \
  --reaction "$REACTION" --action dismissed --expected-version "$VER"
```

- Revoke an active binding at any time:

```sh
"$ARTELCTL" block-reactions revoke --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN" \
  --binding "$BINDING" --expected-version 1
```

Revocation immediately closes the scoped SSE stream and causes all 8 scoped endpoints to return `401` (terminating the live agent cleanly), supersedes unstarted `pending`/`received` reactions, and keeps already-recorded `recommended` results readable by the owner.

#### Block-reaction boundaries, verification, and remaining limitations

- **Strictly advisory and read-only toward request work**: The external handler receives only typed cause metadata (`block_source`: `review` vs `acp`, 10 typed `cause_code`s, round/finding/source counts or ACP turn phase/outcome/failure_kind) — never goal text, channel dialogue, decision prose, review finding bodies, file paths, profiles, or secrets. Submitting a recommendation (`advisory_only: true`) never mutates requests, cards, reviews, channel messages, assignments, or Git worktrees, never injects into Codex, never bypasses `revmux` round limits, and never auto-restarts development.
- **Built-in analyzer and ACP boundary**: `block-reactions agent` ships with a deterministic rule-based analyzer over the real typed context (`DeterministicAnalyzer`) and spawns zero nested models. Any future automated model-backed triage stays on Artel's unified ACP path.
- **Isolated acceptance**: `make test-block-reactions-e2e` exercises the full flow on isolated fake ACP/`revmux` substitutes and a loopback SSE proxy (exhausted 5/5 revmux round limit `review_round_limit_failed` -> `inspect_review_findings` without suggesting raising the hard round ceiling vs ACP stall `acp_turn_stalled` -> `inspect_acp_block`, zero work mutation and zero canary leakage, SSE drop + duplicate frame replay dedup, `SIGKILL` during `analyzing` -> `unknown`/`daemon_restart` -> owner `resolve`, cleared block -> `superseded` with zero attempts, full `401` auth isolation matrix, live revocation disconnect, and intact `agterm` notification binding). Live-pilot observation with real models remains a separate step.

### Business metrics and live monitoring

`artelctl stats` reads live operational state (running, queued, waiting for owner decisions, blocked assignments, dependency-waiting cards) alongside historical flow, quality, autonomy, reliability, and nullable usage/cost projections from the owner-only `/v1/stats/...` endpoints in [`api/openapi.yaml`](../api/openapi.yaml). Full metric definitions, period `[from, to)` rules, coverage fields, and JSON examples are documented in [Business Metrics Semantics](metrics.md).

- `stats request` returns live monitoring, request flow, waits, autonomy, reliability, usage, cards, agents, and a separate nullable `external_completion` attestation for work finished outside Artel. Output is JSON by default (`--format json`); pass `--format text` for a concise terminal-safe summary showing both active blocks and any recorded external completion (cannot be combined with `--json`).
- `stats reviews` reads a single-snapshot breakdown of per-round `revmux` telemetry (profile, outcome, gate, blocking count, degradation, duration, and tokens kept strictly separate from ACP) alongside non-overlapping `[from, to)` ACP intervals (`before_first_review`, `during_review`, `between_reviews`, `after_last_review`) by `--request` UUID, surviving daemon restarts without manual artifact inspection.
- `stats task` targets an autonomous work request card via `--card` (the same card UUID used by `artelctl requests card --card`).
- `stats agents` groups effort, reliability, and usage by role, adapter, `profile_key`, and configured model, and filters before aggregation (`--profile` takes an exact `profile_key` or `unknown`).
- `--from` / `--to` accept RFC3339 timestamps (optional fractional seconds) for historical periods; `live` views always evaluate at server-observed `as_of`.

```sh
stats() { "$ARTELCTL" stats "$@" --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN"; }
stats project --project "$PROJECT"
stats project --project "$PROJECT" --from 2026-12-12T09:00:00Z --to 2026-12-12T10:00:00Z
stats request --request "$REQUEST"
stats request --request "$REQUEST" --format text
stats reviews --request "$REQUEST"
stats task --card "$CARD" --request "$REQUEST"
stats agents --project "$PROJECT" --role coordinator --adapter codex --profile "$PROFILE_KEY"
```

<!-- smoke:stats-cli -->
```sh
"$ARTELCTL" stats agents --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN"
```

Isolated end-to-end verification (live work, completed work with review returns and partial usage, mandatory `revmux` `major -> rework -> pass` review-round metrics across repeated reads and daemon restart without artifact reading, missing usage, agent `--profile` filtering, historical periods, and auth boundaries): `make test-stats-e2e`.

#### Recording work finished outside Artel (`requests external-completion`)

When a request remains blocked or unfinished inside Artel and is finished externally (for example, after exhausting the `revmux` round limit), an initiator with owner credentials can record one separate attestation without mutating request state, lifting blocks, waking agents, running Git, or altering published autonomy metrics:

```sh
"$ARTELCTL" requests external-completion \
  --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN" \
  --request "$REQUEST" --revision "$FINAL_SHA" \
  --assistance-source initiator_agent

"$ARTELCTL" stats request --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN" --request "$REQUEST"
"$ARTELCTL" stats request --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN" --request "$REQUEST" --format text
```

- **Owner-only boundary**: `PUT /acp/v1/requests/{request}/external-completion` requires the owner bearer token (`--token-file`, `ARTEL_TOKEN_FILE`, or XDG owner token). Both `--agent-file` and non-empty `ARTEL_REQUEST_CREDENTIAL_FILE` (including mixed credentials) are rejected fail-closed with exit `2` before token lookup or HTTP so participant contexts never fall back to `ARTEL_TOKEN_FILE` or XDG owner tokens; participant/claim credentials or `X-Artel-Participant`/`X-Artel-Claim` headers sent over HTTP are rejected with HTTP `401`.
- **Claimed vs observed separation**: `--revision` accepts only a syntax-checked full lowercase hex Git SHA (40-char SHA-1 or 64-char SHA-256) without executing Git or verifying commit existence or publication. `--assistance-source` declares `human`, `initiator_agent`, or `unknown` (default `unknown` when omitted; owner credentials alone never prove human participation). Free-text fields, dialogue, and secrets are rejected. The server records `observed.recorded_at` and `observed.recorded_by_credential: "owner"` separately from `claimed`.
- **Single record, idempotent repeat, conflict protection**: at most one external completion is stored per request. Replaying with the same `--request-id` returns the saved `201` receipt verbatim; repeating the exact same `(revision, assistance_source)` with a new key returns HTTP `200` and preserves the original `observed.recorded_at`. Attempting to write a different `revision` or `assistance_source` fails with HTTP `409` without overwriting.
- **No lifecycle or metric side effects**: after a daemon restart, both the original block (`live.blocked`, `flow.state`) and `external_completion` remain visible in `stats request` (JSON and `--format text`), while `flow.completed_at`, `autonomy.owner_messages`, `autonomy.completed_without_recorded_owner_help`, and `stats project` completion counts remain unchanged.

#### Closing a blocked request finished outside Artel (`requests close-external`)

After recording the external completion, use `requests events --request "$REQUEST_ID"` to read the block history. While `has_more` is true, repeat the command with `--after NEXT_AFTER` using the previous page's `next_after`. Once `has_more` is false, select the current `work_blocked` event for the blocked participant. Confirm its `event_id` and the full `external_completion.claimed.revision` from the saved evidence.

```bash
"$ARTELCTL" requests close-external \
  --endpoint "$ENDPOINT" --token-file "$TOKEN_FILE" --request "$REQUEST_ID" \
  --revision "$EXTERNAL_SHA" --block-event-id "$BLOCK_EVENT_ID" \
  --reason "The work was completed outside Artel after the review round limit." \
  --request-id "$CLOSURE_REQUEST_ID"
```

The owner-only `PUT /acp/v1/requests/{request}/close-external` validates the evidence and either the current block (`--block-event-id`) or—when no block is active and mandatory `revmux` review rounds are exhausted (`consumed >= effective_max`, latest round non-`passed`, zero active/blocked/pending ACP work, and zero open owner decisions)—the latest review round (`--expected-review-id`, mutually exclusive with `--block-event-id`) in one transaction. It rejects an archived project, a stale or unrelated event/review, missing or different evidence, ACP in setup or running, pending or running review, unsuperseded queued or running acceptance checks, active tech-ops, and active plan research (including queued attempts) with HTTP 409. An event for a degraded round without a blocked participant is insufficient. Supply a nonempty reason up to 8192 UTF-8 bytes after trimming. Pass optional `--cancel-flow` (`"cancel_flow": true`) on a new closure to atomically cancel the linked open flow unit accounting in the same transaction using the trimmed reason (failing closed with HTTP 409 if the request is not linked to a flow unit, is not the latest attempt, or the unit is already delivered or cancelled); without `--cancel-flow`, any linked flow unit keeps its current state (never auto-delivered), the JSON receipt records closure-time `flow_unit_id` and `flow_outcome_at_close` (`open` | `cancelled` | `delivered`), and the CLI prints a one-line note to `stderr` (keeping `stdout` pure JSON) pointing to `artelctl flow confirm --help` / `artelctl flow cancel --help` when the unit was `open` at closure. Repeat an uncertain response with the same idempotency UUID and normalized payload to retrieve the original JSON receipt, including its server timestamp, even after project archival. A different payload after trimming the reason (including changing `cancel_flow`), or a fresh closure after success, returns HTTP 409.

The request moves to `closed_external`. `requests show` exposes the closure in `external_closure` and returns `result: null`. The `request_closed_external` event carries only lifecycle identifiers and time. Card, question, review and event history stays readable. Current waits and blocks stop at closure. The request moves into the TUI's read-only completed section with the label «Закрыт владельцем». Normal completion and autonomy counts, review gates, merge status and dependent delivery eligibility still require their existing evidence. The operation launches or interrupts no ACP work or review.

### Offline agent efficiency analysis (Epic 12)

`artel-efficiency` (`build/bin/artel-efficiency`, built by `make build`) is a standalone, strictly offline, read-only CLI utility for owners and calling agents to analyze saved `artelctl stats` JSON reports, `artelctl requests reviews|review|transitions` histories, JSON bundle manifests (`artel_efficiency_bundle_v1`), and pipe-delimited summary tables (`.psv`). It never connects to `arteld`, never opens SQLite, never reads credentials/env/dialogue, never launches models or `revmux`, and never mutates Artel state.

```sh
# 1. Build binaries (includes build/bin/artel-efficiency)
make build

# 2. Reproduce the Russian report over the four pilot request aggregates
./build/bin/artel-efficiency \
  --summary-table docs/experiments/agent-efficiency/pilot-four-requests.psv \
  --format text

# 3. Run on isolated synthetic examples (complete vs incomplete telemetry)
./build/bin/artel-efficiency --input docs/experiments/agent-efficiency/examples/full-telemetry --format text
./build/bin/artel-efficiency --input docs/experiments/agent-efficiency/examples/incomplete-telemetry --format markdown

# 4. Machine-readable JSON output for calling agents or saved report files
./build/bin/artel-efficiency \
  --input docs/experiments/agent-efficiency/examples/full-telemetry \
  --format json --output /tmp/artel-efficiency-sample.json
```

To analyze saved reports from an isolated Artel daemon run, export the JSON outputs to a private directory and run `artel-efficiency --input <DIR>` offline:

```sh
# Optional capture from an isolated daemon (using ARTELCTL, ARTEL_ENDPOINT, ARTEL_TOKEN, REQUEST)
mkdir -p "$ARTEL_TMP/reports/$REQUEST"
"$ARTELCTL" stats request --request "$REQUEST" --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN" \
  > "$ARTEL_TMP/reports/$REQUEST/stats-request.json"
"$ARTELCTL" stats agents --request "$REQUEST" --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN" \
  > "$ARTEL_TMP/reports/$REQUEST/stats-agents.json"
"$ARTELCTL" requests reviews --request "$REQUEST" --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN" \
  > "$ARTEL_TMP/reports/$REQUEST/reviews.json"
# When revmux had >1 round, also capture a bounded rework slice starting at round 1 finished_at:
# "$ARTELCTL" stats request --request "$REQUEST" --from "$ROUND1_FINISHED_AT" ... > stats-request-after-r1.json

./build/bin/artel-efficiency --input "$ARTEL_TMP/reports/$REQUEST" --format text
```

Flags and exit codes:
- `--input PATH` (repeatable): saved JSON report, `artel_efficiency_bundle_v1` manifest, `.psv`/`.txt` summary table, or directory (when a directory contains `bundle.json`, the manifest is loaded directly without double-reading referenced files).
- `--summary-table PATH` (repeatable): explicit pipe-delimited summary table.
- `--format text|markdown|json` (default `text`), `--title TEXT`, `--output PATH`, `--version`, `--help`.
- Exit codes: `0` success, `1` file I/O or JSON/schema validation error, `2` invalid flags or arguments.
- Semantics: never sums overlapping token counters or overlapping scopes (`project` / `request` / `task` / `agents` / overlapping windows), preserves `null` vs explicit `0` vs `overflow`, keeps `cost.by_currency` strictly per currency, excludes `revmux` model usage from `artelctl stats`, flags role-model confounding and incomplete `next_after` pagination, and separates verified observations from hypotheses, attribution gaps, and experiment criteria. See the [Epic 12 pilot report](experiments/agent-efficiency/README.md).

Each bundle request entry must reference a single request UUID across metrics, reviews and transitions. Conflicts report both source paths and IDs. Only the selected snapshot supplies the outcome hint. Conflicting hints for the same window and observation time produce `conflicting_outcome_hints` and the exported state takes precedence.

In request rollups, `roles[].claims_known_requests` counts requests contributing to the role's ACP turn count. `usage_known_requests` measures coverage of the role's usage breakdown separately. A task export covers only the supplied developer cards. Each cohort reports `coordinator_usage_known_requests` and `developer_usage_known_requests`. A role average requires coverage of every request in that cohort and a total token count for each turn.

Bundle summaries in `summary_rows` and `requests[].summary` require explicit nonnegative `revmux_rounds`, `card_returns`, `coordinator.acp_turns` and `developer.acp_turns`. A table row matching a UUID-linked summary by label and measurements counts once. If several distinct UUIDs match, each UUID counts once and the unlinked copy produces an `ambiguous_summary_input` warning.

In JSON, `review_summary.detailed_round_count` counts exported rounds. When `details_complete` is false, outcome totals such as `failed_rounds` are null. The optional `observed_outcomes` covers only exported details. Across disjoint request windows only transition counts are additive. Completion cohorts and lifetime quality figures remain available per window and are null in the combined quality object. Known gaps in cached reads suppress the derived share and remainder even if other rows lack per-turn coverage.

A terminal empty review page bound to a request confirms zero rounds. The terminal list must cover the last observed detail. A larger replacement page may close an earlier partial page. The `notes` array from a bundle is included in the output.

For requests assembled from separate periods, the last chronological period defines the end of the combined window. A newer export covering the lifetime through the original snapshot’s exact end can refresh claims in that period. Nested attribution windows do not contribute twice. A gap after the refreshed period preserves both disjoint totals and emits `window_gap`. If an earlier export still had an open claim, refresh that export to obtain the outcome and usage. Until then `stale_open_claims` marks the request, `usage_complete` is false, and `reliability.open_turns` is null with `outcomes_incomplete` set. The latest snapshot supplies the count of unresolved blocks. Project fallback uses `per_request_totals` for aggregate waits and preserves the wall-clock union in the project view.

Role claim counts may be known from effort even when the groups omit usage. Check `usage_known` before using role counters and `usage_complete` before comparing roles. Task-only reports cannot prove complete developer coverage. When card windows differ, the request has no single window and the report sets `mixed_windows`.

## Opt-in observer operations

Keep the isolated variables above. Provisioning may precede listener activation.
To accept reports, restart only your temporary daemon with the same arguments plus
`--observer-socket "$ARTEL_SOCKET"`. Use an absolute socket path in a private 0700
directory (socket 0600); a short path avoids Unix path-length limits.
Set `ARTEL_SOCKET="$ARTEL_TMP/observer/observer.sock"` and
`ARTEL_CONFIG="$ARTEL_TMP/observer/config.json"`.

<!-- smoke:observer-cli -->
```sh
"$ARTELCTL" observer provision --name "Fictional observer" --observer-socket "$ARTEL_SOCKET" --output "$ARTEL_CONFIG" --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN"
"$ARTELCTL" observer provision --resume "$ARTEL_CONFIG" --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN"
"$ARTELCTL" observer list --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN"
```

Provision persists a private pending config/token before owner PUT. A lost response
or interrupted confirmation is recovered by `--resume` with the saved payload/key;
never regenerate a credential to retry. Only confirmed config is usable. Never
print its token or put it in argv, prompts, provider settings or screenshots.
JSON output is public IDs/results only; syntax errors exit 2, API/auth errors 1.

From the repository root, build the manual extension with `make observer-build` and load it in Pi with
`ARTEL_OBSERVER_CONFIG="$ARTEL_CONFIG" pi -e "$PWD/integrations/pi-observer/dist/index.mjs"`.
You can also copy the three dist files together and load the copied `index.mjs` by absolute path.
Do not place it in `.pi/extensions` or global settings. No config means inert;
missing observation capabilities, unsupported Node or unsafe/pending config disables observation. The pinned Pi SDK version is a test dependency, not an exact runtime version requirement.

Use the list JSON to select full observer/runtime/project UUIDs and current observer
version. `artelctl observer bind --id UUID --runtime-id UUID --project-id UUID
--expected-version N` selects a candidate; repeat with another candidate/project
for explicit rebind. `unbind` and `revoke` take `--id UUID --expected-version N`.
All accept the owner endpoint/token-file options above and `--idempotency-key UUID`;
retain the same key/body for uncertain mutation retries. A conflict requires fresh
list/version and an explicit decision.

For prune, inspect `artelctl observer list --json`. In the target observer, review
all `runtimes` with `prune_eligible: true` and confirm each `registration.runtime_id`.
Run `artelctl observer prune --id OBSERVER_UUID --expected-version N --runtime-id
RUNTIME_UUID`, repeating `--runtime-id` once for every additional confirmed ID.
The CLI never fetches or approves IDs on your behalf. The owner `POST
/v1/observers/{observer_id}/prune` JSON body must contain `expected_version` and
`expected_runtime_ids` (1–8 unique canonical non-nil UUIDs, in any order). With the original key, version and equivalent set, replay returns the original
result even after retirement. A changed version or set under a recorded key
returns `409 idempotency_conflict`. With a new key, a stale version or exact set
returns `409 version_conflict` without retiring anything, including when a new
candidate registers without a version bump. Refresh the registry and reconfirm.
When listing against an older daemon, absent `prune_eligible` means unknown, not
ineligible.

Upgrade the daemon and CLI together; the old version-only request now
returns 400 and the updated clients do not fall back. There is no data migration.

## Opt-in delivery (owner commission to one bound Pi session)

Delivery is off by default and separate from observation: the same Unix listener
serves `/delivery/v1/*` under a dedicated delivery credential, and the existing
observer token can never read commissions. One installation holds at most one
non-revoked binding; enable stays `pending` until a writer with the exact bound
runtime/project/session/generation and original journal ID attaches.

Select the exact observer/runtime/project/session UUIDs from
`artelctl observer list --json`, then:

```sh
"$ARTELCTL" delivery enable --id OBSERVER_UUID --runtime-id RUNTIME_UUID \
  --project-id PROJECT_UUID --pi-session-id SESSION_UUID \
  --observer-socket "$ARTEL_SOCKET" \
  --output "$(dirname "$ARTEL_CONFIG")/delivery.json" \
  --expected-version N --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN"
"$ARTELCTL" delivery revoke --id OBSERVER_UUID --binding-id BINDING_UUID \
  --output "$(dirname "$ARTEL_CONFIG")/delivery.json" \
  --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN"
```

Enable persists a private pending record (original request, retry key, and a
reference to the delivery token it writes next to the config directory) before
the first HTTP request; a lost response is recovered with
`delivery enable --resume PENDING_PATH` using the original key — never regenerate
a credential to retry. The confirmed writer config and the delivery token land
in the same private directory as the observer config (the writer discovers
`delivery.json` next to its `ARTEL_OBSERVER_CONFIG`) only after server
confirmation; the extension picks them up without restarting the bound runtime.
JSON output is public IDs/paths only.

The owner sends a commission with `POST /v1/tasks/{id}/messages`, supplying
the assignment's delivery binding, instance ID and text. Pi includes this text in its provider context.
Statuses are `stored` → «Сохранено»,
`unknown` → «Исход неизвестен», `observed` → «Pi начал подготовку хода».
`observed` only means the exact `before_agent_start` observation; an unknown
outcome never triggers an automatic resend, and the same request with the same
key returns the original record. Closing the task or archiving the project
permanently blocks undelivered commissions; reopening does not resume them.

Isolated end-to-end proof: `python3 -B integrations/pi-observer/tests/delivery_pty.py`
with a real temporary daemon and pinned Pi.
Reusing a legacy prune key with an exact-set body returns an idempotency conflict.
If a legacy prune outcome is uncertain, inspect the current registry and any
available prior result rather than blindly submitting another prune.

## Submitted Git candidates and imported revmux reviews

A submitted result is an immutable owner assertion about one exact `base`/`head`
pair. The repository identity is the canonical absolute Git common-dir, not the
project root or current worktree `HEAD`. Importing a review changes neither task
state nor queue/assignment. `range_source: operator` records the provenance of
the SHA claim; it is not independent Git or CI verification. Report references
are selectable display data only: Artel never opens a path/URI or copies raw
findings into SQLite.

For an isolated manual cycle, keep the temporary daemon and private variables
from the first example. Create a project and task through the owner API and read the task UUID from the response. From source, run `make observer-build`, then launch Pi in a
**separate ordinary terminal**, without agterm:

```sh
ARTEL_OBSERVER_CONFIG="$ARTEL_CONFIG" pi -e "$PWD/integrations/pi-observer/dist/index.mjs"
```

Wait until the observer registry shows the runtime and Pi session UUIDs, then
configure the explicitly opted-in delivery binding above with those values.
Only after the binding is active, send one commission containing that exact
task UUID through the owner API. Pi runs only in that terminal; Artel does not launch
it or infer a commit/result from activity. After the owner has literal full commit SHAs, create a private pre-run
binding and submit the selected candidate (all placeholders must be replaced
with values from this disposable instance):

```sh
mkdir -m 700 "$ARTEL_TMP/review"
SUBMIT_JSON=$("$ARTELCTL" results submit --task-id "$TASK_ID" --repo "$REPO" \
  --base "$BASE" --head "$HEAD" --summary "Ready for owner review" \
  --expected-result-id "" --binding "$ARTEL_TMP/review/first.binding.json" \
  --revmux-task "$REVMUX_TASK" --run "$RUN_ID" --request-id "$SUBMIT_REQUEST_ID" \
  --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN")
RESULT_ID=$(printf '%s\n' "$SUBMIT_JSON" | python3 -c 'import json,sys; print(json.load(sys.stdin)["id"])')
```

Before the external run, the binding fixes repo/task/run/base/head. Run revmux
yourself outside Artel in a clean worktree with both SHAs as literals, then put
its completed `manifest.json` and `findings.json` in one local directory. Import
only normalized evidence, naming every required `name=executor` pair explicitly:

```sh
ATTACH_JSON=$("$ARTELCTL" reviews attach --task-id "$TASK_ID" --result-id "$RESULT_ID" \
  --binding "$ARTEL_TMP/review/first.binding.json" --report-dir "$REPORT_DIR" \
  --required-source reviewer=pi --request-id "$ATTACH_REQUEST_ID" \
  --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN")
```

Repeat the **same command with the same request ID** after an uncertain response;
the diagnostic prints the effective ID when the outcome is unknown (including
mutation 5xx responses) or writing a committed receipt to stdout returns an error.
Exact receipt replay requires the same normalized payload hash. When the current
roster includes manifest-only rows or a counted item has no source attribution,
the CLI first POSTs to `…/reviews/legacy-receipt` with the old payload derived
from the actual `findings.json` roster and counts. The lookup returns only the
exact original legacy receipt and never writes. On a miss, the CLI submits the
current normalization only if every counted item has source attribution. A
legacy hash conflict is not retried as a fresh attachment.

For a fresh attachment, `manifest.finished_at` must contain a non-whitespace
character, and two non-empty `scope_path` values in manifest/findings must
match literally. Neither path is opened. Missing optional scope metadata stays
compatible. If a pair fails only these newer rules, the CLI preserves the
original stage-5a normalized payload for recovery: it uses the legacy lookup
first when its payload differs, then the read-only `…/reviews/receipt` lookup.
The latter accepts either legacy or current exact receipt bytes by original
method/path, key and payload hash, without filtering the stored body format.
A miss returns the artifact validation error without a writing POST; an older
daemon's 404 is not a fallback to attach. Valid attachments add no recovery
request. Recovery must leave reviews, events and receipts unchanged.

Artifact files must be regular files even during receipt recovery. If an old
archive used symlinked `manifest.json` or `findings.json`, replace the links
with regular copies of the unchanged target files in the same report directory
before retrying. Changing the canonical report directory changes the payload.

Exact replays retain original bytes and counters, whereas fresh writes are
limited to 128 source rows and safe-integer counters, and GET projections
saturate out-of-range legacy counters and flag inconsistent evidence. An
identical already-attached repo/task/run with a fresh request ID returns the
original review without another event only if the payload passes current
validation and the project is not archived.
Exact receipt replay with the original request ID remains available after
archival. Read the candidate with `GET /v1/tasks/{task_id}/results/current` and
its evidence with `GET /v1/tasks/{task_id}/results/current/reviews`. History includes prior candidates and reviews.

After a new commit, submit its full SHA with `--expected-result-id "$RESULT_ID"`,
a new binding path/run and a new request ID. Capture the returned new result ID
for subsequent decisions. The old review remains attached to the old candidate
and is visible in history; it does not review the new SHA. A late identical
`reviews attach` for the old result is still historical. To accept or return a candidate, send the current result ID in the manual task transition. The contract is in the [owner API](../api/openapi.yaml).

`make test-e2e` uses a real bound Pi PTY and a temporary daemon. The fixture sends a commission over HTTP, submits Git candidates with `artelctl results submit`, and attaches a synthetic manifest and findings with `artelctl reviews attach`.

## Owner questions and asynchronous answers (stage 4b)

This is a local code slice for one owner and one delivery grant, not a global
inbox, installation or pilot. It is disabled unless the owner creates a **new**
grant with the explicit option; an existing grant cannot be upgraded in place:

```sh
"$ARTELCTL" delivery enable --id OBSERVER_UUID --runtime-id RUNTIME_UUID \
  --project-id PROJECT_UUID --pi-session-id SESSION_UUID \
  --observer-socket "$ARTEL_SOCKET" --allow-owner-questions \
  --output "$(dirname "$ARTEL_CONFIG")/delivery.json" \
  --expected-version N --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN"
```

The confirmed config records `allow_owner_questions: true`, and attach fixes
capability `owner_questions_v1` to the accepted writer. `delivery enable
--resume PENDING_PATH` replays the original option and key; it cannot add or
change the option. Revoke the old grant and explicitly enable a new one to
change this choice. Observation config alone grants neither questions nor
delivery, and the owner credential is never given to Pi.

The owner snapshot lists task UUIDs. The owner supplies
that exact UUID to Pi in a stage-4a commission or manually. Only then can the
opted-in extension's `artel_ask_owner` tool be called with `task_id` and `text`;
it does not search tasks. The tool waits only for question storage and returns
its question ID and `stored`, never the owner's answer. An unconfirmed ACK means
storage is unconfirmed, not successful. A new tool call is a new question; there
is no text deduplication or automatic retry after restart.

The owner answers once through the task question endpoint. The immutable answer and its row in
the existing delivery queue commit atomically. Writer readiness is not required
to save an answer while the question, task/project and original grant remain
eligible. The answer later enters the **same Pi session** as custom message
`artel-owner-answer`, with separate JSON `question` and `answer` fields in the
conversation context, only
when that session is idle. It does not replace manual input or follow a changed
assignment. Question state `open` / `answered` / `closed` is separate from answer
delivery state `stored` / `unknown` / `observed` and its block reason. An answer
POST replay confirms the original stored answer, not current delivery status.
`observed` means only the matching custom `before_agent_start` receipt for the
question/message/attempt/session; it does not prove provider receipt, agent
completion or task completion. An unknown outcome never auto-resends. Restart
may republish an already saved receipt without another Pi call, but cannot
recover a missing journal or turn an uncertain spend into a safe retry.

Closing the task, archiving the project, revoking the grant or confirming an
assignment change closes unanswered questions and permanently blocks affected
undelivered answers with `task_closed`, `project_archived` or
`delivery_revoked`. Saved question/answer history and an already recorded
`observed` remain readable. Reopen/unarchive or a new grant does not reopen the
old queue. Stopping Pi alone does not close a question: an answer can be saved
offline, but a replacement runtime cannot inherit the grant even with the same
Pi-session UUID. Close/archive/revoke before verify prevents a new authorized
Pi call; after verify it cannot promise to cancel that call. A matching receipt
can still be accepted after close/archive under the unchanged grant; after
revoke or assignment change a first receipt is rejected and existing `observed`
is not downgraded. A revoked delivery credential cannot read old history.

Question and answer text is sent to the provider configured in Pi as part of the
conversation context. An observation does not confirm delivery
to that provider or completion of the Pi turn. Artel does not execute the text,
grant permissions, run agents or change task state; the new Pi turn retains the
ordinary capabilities and risks of its own runtime.

Each question and answer is non-empty valid UTF-8 without NUL and at most 4 KiB;
question/answer POST bodies are at most 32 KiB. Owner question pages contain at
most five rows and 320 KiB.
The delivery `next` response remains bounded to
64 KiB. Text is absent from observer telemetry, domain events/SSE and logs.
There is no editing, TTL, broadcast, remote access, blocking wait in Pi or
automatic task transition.

Compatibility and SQLite rollback are deliberately one-way. Opening a v3
database atomically migrates it through v4 and v5 to v6 and retains existing
commissions, attempts, receipts and identity while adding submitted results and
reviews. The v6 migration adds the current-candidate review index, including for
existing v5 databases. A failed migration leaves the previous version intact.
Older binaries refuse the v6 database without changing its data or identity:
in-place downgrade is unsupported.
Absent/false `allow_owner_questions` preserves the v3 enable/revoke wire and
receipt hashes and ordinary stage-4a delivery. The base extension can continue
ordinary commissions but cannot ask questions or receive answer text. Opted-in
writer requests pin the database in every step, and a receipt replay checks
the current writer and assignment. A new
opted-in CLI request to an old daemon is rejected without a server grant or
confirmed writer config.

Contract: [owner and delivery API](../api/openapi.yaml). The isolated real-Pi /
daemon / owner HTTP oracle is
`./scripts/with-test-binaries python3 -B integrations/pi-observer/tests/questions_pty.py`.

Identity separates database UUID, credential-scoped observer UUID, Pi session UUID,
fresh runtime UUID and server generation. New/reload/resume/fork requires a new
explicit binding; daemon reconnect retains runtime. Reports never assign writers,
complete tasks, send messages, verify MRs or deliver work. The owner can read the registry over HTTP. Reports heartbeat every 5 seconds, coalesce
at least 250 ms, one in-flight/latest pending, request deadline 2 seconds and
reconnect backoff 1–30 seconds. Freshness expires at 20 seconds; daemon restart is
stale until a new report. Activity is not business completion or crash detection
without delay. Observer state has no domain event/SSE cursor effects.

Credentials are per-observer SHA-256 verifiers server-side; observer tokens cannot
access owner/task APIs. Scoped token is not a sandbox against arbitrary same-UID
code reading files. Metadata is limited to IDs, cwd, versions, provider/model,
activity/tool count and typed terminal UUID hints; no prompt/response, tool names/
arguments/output, UI prompt text, history, environment or provider credentials.
Database replacement, auth, retired runtime and capacity failures stop transmission
for owner action, never automatic provisioning or binding.

Limits: 256 observers including revoked, 8 full runtimes and 1024 lifetime identities
per credential, 256 audit entries per observer. Prune removes only eligible unbound/
superseded/stopped payloads, never the bound runtime/manual history; permanent
retirement markers prevent resurrection and still consume the identity quota.
At identity exhaustion explicitly provision/connect/bind a new observer then revoke
the old one; no binding transfer or automatic GC. At 256 observers stop for owner
decision. Revocation immediately blocks all observer requests.

Contracts: [owner API](../api/openapi.yaml), [observer API](../api/observer-openapi.yaml).
Completed v3 plans in `docs/plans/completed/` are historical evidence, not active
runtime instructions; this stable page remains the entry point.

## Read-only multi-project TUI (`arteltui`)

`arteltui` is a standalone Go terminal overview binary with a Russian UI for watching all active projects served by one local `arteld` instance (Epic 9, steps 1 and 2a, plus read-only activity, live downstream tasks Kanban observation, two-level `Request → RequestCard` view, shared-file overlap, and Inbox). It is strictly read-only by default (refusing all `POST` calls unless started with `--write`), never opens SQLite directly, and has no `agterm` or external terminal dependency. It reads bounded current-state snapshots via owner-only `GET /v1/overview` (using partial SQLite indexes without scanning closed request history, separating attention—including open owner questions, blockers, and actionable `awaiting_approval`/`research_blocked` plan approvals—live executors (`setup`/`running` ACP turns and `pending`/`running` `revmux` reviews), and other `in_progress` requests from an independent reserved `queued_requests` slice (`queue_limit`, `queued_truncated`) and compact independently paginated `open_questions` (`question_limit`, `question_after`, `questions_truncated`, `total_open_questions`), with `attention_truncated`/`active_truncated` continuation flags, `open_after` cursor pagination, and response-size backoff), owner-only tasks board pages via `GET /v1/kanban/tasks` (without `/v1/kanban/goals` or `goal_id`), on-demand changed-path and sibling shared-file snapshots for one open active request via `GET /v1/kanban/requests/{id}/files`, on-demand detail `GET` endpoints (loading full options/scope/recommendation from the bounded `GET /acp/v1/requests/{id}/decisions` history of the request details, historical `RequestMetrics`, and—only when opening the «Время и ревью» report for one selected request—`GET /v1/stats/requests/{id}/reviews` plus the same bounded decisions read reduced to identifiers and timestamps, while updating live timers from compact overview ticks without overwriting de-overlapped ACP effort and caching settled completed details/reports; with boundary-aware preview secret redaction, source/participant/timestamp-matched blocker notices, unambiguous display quoting, and Bash-safe `--choice=...` literals), and live `/acp/v1/stream` SSE wakeups after a bounded tail catch-up (falling back to periodic polling when historical events exceed the catch-up window). Starting with explicit `--write` unlocks confirmed owner answers (`answer`), plan-approval decisions (`plan-decision`), fenced research retries (`research-retry`), `done` follow-up creation (`w`), and per-card executor switching (`s`), while fresh request creation, unblock messages, card/project management, and delivery controls stay in `artelctl` (or `artel run`/`rework`/`retry`).

### Build and run

Build with `make build`, which produces `build/bin/artel` (unified owner CLI with embedded TUI) and `build/bin/arteltui` alongside `arteld` and `artelctl`. Launch in any standard interactive terminal (TTY):

```sh
# Unified owner CLI (opens Kanban TUI with no arguments, or runs day-to-day commands inside $REPO):
export ARTEL="${ARTEL_TEST_BIN_DIR:-$PWD/build/bin}/artel" ARTELTUI="${ARTEL_TEST_BIN_DIR:-$PWD/build/bin}/arteltui"
export ARTEL_TOKEN_FILE="$ARTEL_TOKEN"
"$ARTEL" --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN"
"$ARTEL" run --root "$REPO" "Add validation for empty config"
"$ARTEL" status --root "$REPO"
"$ARTEL" diff 1
"$ARTEL" accept 1 --root "$REPO"
"$ARTEL" rework 1 "Handle missing trailing slash"
"$ARTEL" retry 1 --agent dev-alt
# Standalone TUI entrypoint (equivalent to `artel` with no subcommand):
"$ARTELTUI" --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN"
# Explicit owner write mode (opt-in; default remains strictly read-only):
"$ARTEL" --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN" --write
```

`arteld --help` / `-h` and `arteld --version` exit `0` immediately before daemon discovery, SQLite open, or socket bind, sharing `internal/version` with `artel`, `artelctl`, `arteltui`, and `artel-efficiency`.

Owner-only HTTP helpers added for `artel` and Kanban hygiene (schema v45–v46):
- `GET /v1/requests/by-number/{short_id}` resolves a monotonic `#N` (`request_numbers`, unified across work requests and coordinator cards in schema v46; hidden 1:1 `direct`-mode cards share their parent request `#N`) to `{short_id, kind, request_id, request_short_id, project_id, state}` (plus `card_id`, `card_title`, `card_stage` when `kind: "card"`). In `artel` CLI, `artel retry <card-#N> --agent PROFILE` targets that exact card directly without `--card UUID` (rejecting conflicting `--card`/`--role` with exit `2`), `artel diff <card-#N>` prints the parent request's unified diff with an explicit card/request header (pure JSON with `--json`), `artel accept <card-#N>` and `artel rework <card-#N>` fail closed (`0 POST`) directing the owner to the parent request `#N` (or `artel retry <card-#N>` for open tasks), and `artel status` shows compact indented `#N` sub-lines for numbered cards under their parent request without duplicating `direct`-mode tasks.
- `GET /v1/kanban/tasks?closed=recent|all` and `GET /v1/overview?closed=recent|all` optionally hide terminal requests (`done`, `closed_external`, `rejected`) closed `>= 168h` ago before `LIMIT+1` while keeping `done` requests that participate in unfinished `merge-train` or `delivery-groups` pipelines visible (`all` remains the API default; `arteltui` and `artel` pass `closed=recent` by default and toggle live via `z`/`я`).
- `GET /v1/requests/{id}/diff?scope=local|chain` returns a bounded (512 KiB sanitized output cap), read-only unified diff verified against `repo_common_dir` (hiding sensitive paths including both sides of renames and copies via `--find-copies-harder` and literal/exclude pathspecs, disabling ext-diff/textconv/lazy-fetch, and working even after worktree cleanup). Path filtering and terminal escape sanitization do not scan arbitrary source file contents for secrets; the endpoint stays strictly owner-only.

Options and defaults:
- `--endpoint URL`: numeric IPv4 loopback daemon URL (defaults to `ARTEL_ENDPOINT` or local daemon discovery).
- `--token-file PATH`: private owner token file (defaults to `ARTEL_TOKEN_FILE` or the XDG owner token path). Token contents are never displayed or logged, and any occurrence of the known owner token in untrusted daemon text is redacted (`[СКРЫТО]`) before wrapping or truncation.
- `--refresh DURATION`: background HTTP refresh cadence between `100ms` and `60s` (default `2s`; live SSE events trigger immediate refreshes when caught up, and periodic polling continues automatically if SSE catch-up is bounded out or disconnected).
- `--help` / `-h` and `--version` exit `0`; invalid options exit `2`; missing/unsafe credentials or non-TTY execution exit `1` without touching terminal modes.

Request details combine `GET /v1/overview` with `GET /v1/stats/requests/{id}`. Overview provides the current ACP attempt, its latest confirmed action and revmux status. Request metrics confirm the participant, phase and claim ID and provide individual queue reasons and unfinished dependencies. A ready assignment has an unknown delay cause. A deferred setup retry shows its deadline and waits for updated data when the deadline passes.

The action age advances from the age reported by the server plus monotonic time since receipt of the overview page containing it. Turn duration is displayed separately. If an adapter reports a launch without an outcome, the outcome remains unknown until another fact arrives. Disagreement or lost connectivity is visible with the last snapshot time. An open request automatically reconciles after reconnecting, including when returning from help.

An open request retries a failed detail read on the next successful overview refresh. If a completed request still has a running agent, its metrics remain provisional. The TUI backs off between reads and limits automatic metrics attempts to three per unchanged request. Press `r` to retry immediately. Only settled details are cached across reopens.

If the entire project disappears from the active overview, an open question or blocker stays marked as stale until request details confirm an answer or a cleared blocker.

### Layout and keyboard controls

The main screen stays anchored to one compact cross-project layout:
- **Status header**: distinguishes `Загрузка…`, `Свежие`, `Нет данных`, `неполные метрики`, `показана часть истории`, `Ошибка доступа 401`, and `Связь потеряна` (retaining last known data and recovering automatically when `arteld` returns), keeping the status badge visible even on narrow terminals.
- **Pinned attention block**: always visible at the top across all projects with total counts of open owner questions and active blockers (adapting header phrasing on narrow terminals so both counts remain visible).
- **Active projects strip**: displays up to two wrapped lines summarizing active projects along with the total active and empty-project counters (`Проекты (N, пустых: M)`), marking empty projects with `(пуст)`.
- **Unified request feed**: active, review-in-progress (`Ревью: выполняется` / `Ревью: в очереди`), waiting, and blocked requests at the top (showing project name, current task, verified current agent/model or `revmux` / `н/д`, state, elapsed time, and tokens with explicit completeness/missing indicators), queued `todo` requests below, and recent completed requests collapsed by default (`▸ ЗАВЕРШЁННЫЕ (N)`).

Keyboard shortcuts:
- Main screen (`ViewMain`): `↑`/`↓` or `j`/`k` (move selection), `PgUp`/`PgDn` (page), `Home`/`g` and `End`/`G` (top/bottom), `Tab` (switch between attention block and feed), `Enter` or `Space` (open question, blocker, request details, or toggle completed header), `c` (expand/collapse completed requests), `b` or `t` (open Downstream tasks Kanban `ViewKanbanTasks`).
- Downstream tasks Kanban (`ViewKanbanTasks`): `←`/`→` or `h`/`l` (switch columns), `↑`/`↓` or `j`/`k`/`PgUp`/`PgDn`/`Home`/`g`/`End`/`G` (move selection in active column), `Tab` (jump to next non-empty column), `Enter` (open `ViewRequest` for selected task), `f` (cycle project filter), `[`/`p` and `]`/`n` (previous/next page), `Esc` or `Backspace` (leave the board and return to `ViewMain`; reopening with `b`/`t` starts fresh with an empty project filter and page 1).
- Question / blocker detail (`ViewAttention`): `↑`/`↓` or `j`/`k`, `PgUp`/`PgDn`, `Home`/`g`, `End`/`G` (scroll), `Enter` or `d` (open linked request details), `Esc` or `Backspace` (return to previous view).
- Request detail (`ViewRequest`): `↑`/`↓` or `j`/`k`, `PgUp`/`PgDn`, `Home`/`g`, `End`/`G` (scroll), `t` or `Enter` (open «Время и ревью» report), `o` (open active question or blocker when available), `Esc` or `Backspace` (return to previous view; returning to `ViewKanbanTasks` preserves selected ID, project filter, page, column, and scroll).
- «Время и ревью» report (`ViewRequestReport`): `↑`/`↓` or `j`/`k`, `PgUp`/`PgDn`, `Home`/`g`, `End`/`G` (scroll), `p` (open «Приёмка и помощь» for card acceptance, final review, owner-credential records, recoveries, and `external_completion`), `a` (open «Сравнение агентов» for time and token shares), `c` or `Enter` (open «Сравнение карточек»), `Esc` or `Backspace` (return to request details preserving scroll).
- «Приёмка и помощь» (`ViewRequestAcceptance`): `↑`/`↓` or `j`/`k`, `PgUp`/`PgDn`, `Home`/`g`, `End`/`G` (scroll), `Esc` or `Backspace` (return to «Время и ревью» preserving scroll).
- «Сравнение агентов» (`ViewAgentCompare`): `↑`/`↓` or `j`/`k`, `PgUp`/`PgDn`, `Home`/`g`, `End`/`G` (scroll), `Esc` or `Backspace` (return to «Время и ревью» preserving scroll).
- «Сравнение карточек» (`ViewCardCompare`): `↑`/`↓` or `j`/`k` and `PgUp`/`PgDn` (scroll within a tall selected card or at list boundaries before moving selection by `card_id`), `Home`/`g` (first card / top), `End`/`G` (last card / bottom), `Enter` (open «История карточки» for the selected card, including single-card requests), `Esc` or `Backspace` (return to «Время и ревью»).
- «История карточки» (`ViewCardHistory`): `↑`/`↓` or `j`/`k`, `PgUp`/`PgDn`, `Home`/`g` (top), `End`/`G` (bottom of full history), `Esc` or `Backspace` (return to «Сравнение карточек» preserving selected `card_id` and scroll offset).
- Help (`ViewHelp`, opened with `?`): `↑`/`↓` or `j`/`k`, `PgUp`/`PgDn`, `Home`/`g`, `End`/`G` (scroll on narrow/short terminals), `Esc`/`Backspace`/`Enter`/`?`/`h` (close help preserving underlying view selection and scroll).
- Global: `r` (force refresh, invalidating settled completed detail/report/acceptance/agent-comparison/card-comparison/card-history caches and resetting automatic retry budgets), `?` (toggle in-app keybinding help), `q` or `Ctrl+C` (exit cleanly, restoring alternate screen, cursor visibility, and full TTY `termios` without affecting the daemon queue or running agents).

### Live tasks Kanban board and active workspace files (read-only)

`arteltui` starts directly on strictly read-only downstream tasks Kanban observation (`Esc` returns to the multi-project overview; `v` toggles the flat column view—5 permanent columns plus optional `Поставка` and `Неизв. стадия` when non-empty—vs two-level `Request → RequestCard` tree view), Inbox inspection (`i`), and on-demand changed + shared worktree path snapshots (`GET /v1/kanban/requests/{id}/files` including observational `shared_files` overlap across active sibling requests in the same repository; the 50-path limit applies per worktree observation, and sibling inspection runs under its own shared 3-second budget after the primary observation). Passing `--write` explicitly enables confirmed owner answers (`answer`), plan approval decisions (`plan-decision`), fenced research retries (`research-retry` with `expected_version` + `expected_block_id`), `done` follow-up creation (`w`), and card-scoped executor switching (`s`) with `409` draft preservation and read-only receipt reconciliation via `GET /acp/v1/receipts/{key}`. Without `--write`, `tui.Client` physically refuses all `POST` mutations. Separate Agents/Machines views and WebUI remain deferred.

- **Downstream tasks (`GET /v1/kanban/tasks`)** returns one bounded page of cards and cardless requests across active non-archived projects (`project_id` filter applied before limit, `limit` 1..200 with default 100, `after` cursor, 4 MiB cap). Columns map `planned` to `Ожидание`, `development` to `Разработка`, `review` to `Ревью`, `testing` to `Проверка`, `pull_request`/`release` to `Поставка` (with stage detail), `done`/`closed_external` (with explicit external-closure marker) to `Готово`, and unknown stages to a dedicated `Неизв. стадия` column. Cards prioritize title, role, confirmed 3A action and age from matching `acp_turns` (`activity_kind`, `activity_status`, `activity_observed_at`), and wait/question/blocker/review state. For `review_flow_v1` cards, items also surface `card_review_status` (`pending_review`, `rework_requested`, `accepted`, `reverify_required`), `card_review_round`, `responsible_role`/`responsible_actor` (kept distinct from observed ACP activity), `card_revision` separately from integrated `revmux` review SHA (`active_review.revision` / `latest_review.revision`), intermediate-acceptance dependency satisfaction (`card_dependencies`), and fail-closed `unknown_protocol` warnings.
- **Narrow layout, pagination, and fault isolation** switch below 84 columns to one active column with neighbor hints and counters. Truncated pages and pages beyond page 1 state that counts apply to loaded data only. Live refreshes follow the selected ID across stage transitions and mark prior data stale on disconnect. A board error keeps `Esc` return to the overview working.
- **Active request workspace files (`GET /v1/kanban/requests/{id}/files`)** run only while `ViewRequest` is open on an active `in_progress` request with fresh daemon connectivity, rate-limited (5s default) with at most one request in flight and without relying on `(HEAD, index mtime)` alone for uncommitted edits. The server verifies the ready worktree binding before and after reading Git within a 3s per-observation timeout (plus a separate shared 3s budget for sibling overlap inspection across active requests in the same repository) and 512 KiB stream cap using `GIT_OPTIONAL_LOCKS=0` with disabled `fsmonitor`, external filters, and global config. Each worktree observation returns up to 50 sanitized repository-relative paths without file contents or author attribution (with intersecting sibling paths surfaced separately in `shared_files`), hides `.git`, unsafe, control/BiDi, and sensitive names (`.env*`, keys, tokens, `secret`, `credential`), sets `incomplete=true` whenever paths are hidden or truncated, distinguishes unavailability from zero changes, and clears cached files immediately on disconnect, request closure, version/attempt/selection drift, or late responses.

### Request «Время и ревью» report (read-only)

Open **«Время и ревью»** from any active or completed request's detail view (`ViewRequest`) with `t` or `Enter`, and press `Esc` or `Backspace` to return to request details (and again to the main overview without losing feed selection). The report queries only the existing authenticated owner endpoints `GET /v1/stats/requests/{id}` (`artelctl stats request`), `GET /v1/stats/requests/{id}/reviews` (`artelctl stats reviews`), and bounded `GET /acp/v1/requests/{id}/decisions` (`artelctl requests decisions`) on demand for that single request, never across the main feed:

- **Time summary (non-additive categories)**: displays total duration (`flow.lead_time_ms` for completed requests, `flow.open_elapsed_ms` with `выполняется` for `in_progress`, `в очереди` for `todo`, or `состояние неизв.` for `unknown`), queue time (`Очередь до старта` or `В очереди` for `todo` from `flow.queue_time_total_ms` / `flow.queue_time_in_period_ms`), de-overlapped active ACP wall-clock time (`effort.total.wall_clock_active_ms`—also used in `ViewRequest`'s compact `Активно ACP` summary instead of summed parallel turns, with `effort.total.total_ms` shown separately as `сумма ходов` only when turns overlap), coordinator/developer role wall-clock split (explicitly marked as non-additive), and waits (`waits.owner_decision_wait_ms`, `waits.blocked_ms`, deduplicated union `waits.combined_human_wait_ms`, and `waits.overlap_ms` when decision waits and blocks overlap). Overlapping categories are never added together, and live overview ticks never mutate a frozen report snapshot's elapsed time independently of its server-computed waits/effort.
- **Tokens (strictly separate ACP vs `revmux`)**: shows exact integer `usage.total_tokens` with turn coverage (`reported/total ход.`) separately from `revmux.tokens` with round coverage (`reported/total раунд.`).
- **Card returns and owner-role records (request level)**: shows `quality.review_submissions` (`submit`/`resubmit` in `review_flow_v1`, `to = review` in legacy), `quality.review_returns` (`rework` from `review` in `review_flow_v1`, `review -> development` in legacy), and `quality.rework_returns` (`rework` from `review|testing|pull_request|release` in `review_flow_v1`, or `review|testing|pull_request|release|done -> development` in legacy) at request level (press `c` or `Enter` to open the dedicated per-card comparison screen), alongside request-level owner-role counts separating request decisions (`request_decisions`: `owner_decisions_asked`, `owner_decisions_answered` recorded via owner-authenticated `requests answer`, and `owner_decisions_open_at_end`) from owner-authored channel messages (`request_channel` with `author = owner`: `owner_messages`, `confirmed_operational_recoveries` where `released_block = 1`, and `other_owner_contact_messages`, plus automatic setup recoveries when nonzero). These counts never infer that a human was behind an answer.
- **Chronological review rounds and ACP intervals**: interleaves `acp.intervals` (`До раунда 1`, `Между раундами A и B`, `После раунда N`, active `Во время раунда N`, or `Работа ACP (без ревью)` when `total_rounds == 0`) with ordered `rounds[]` (profile, cycle/retry markers, outcome, numeric `gating_count`, `revmux` and daemon duration, and `revmux` tokens). Intervals are strictly chronological and never attribute all work between or after rounds to review fixes.
- **Question events in the shared timeline**: the bounded decision history (up to 8 pages of 50 with page-size backoff; a clipped history is announced as incomplete) is reduced to an identifier plus the recorded ask and answer times before it reaches the report. Question, scope, options, recommendation, choice, and the answering participant are never retained or rendered, and an answer is never attributed to a person or to a review round. Every dated event is its own mark carrying the same short identifier: `Вопрос <id>: запрошен <время>` when the decision was requested and `Вопрос <id>: ответ <время> · ожидание <длительность>` when it was answered; an open question has the ask mark only, extended with `ответа нет`. Marks are interleaved with the existing intervals and rounds by the time of each event without reordering them: a mark is placed before the first interval or round that starts at or after that moment, so it follows the interval containing the event, and overlapping questions keep the order in which the answers were given even when it is the reverse of the ask order. The same timeline serves requests without mandatory revmux, where marks follow `Работа ACP (без ревью)`. When any interval or round lacks a start time, the timeline keeps its order and marks are listed after it in time order with an explicit note; the note is only shown when there are dated marks, a history of nothing but undated events gives it no meaning. When one event of a question has no usable time, the other one still takes its place by its own time and the unknown event is listed explicitly outside the sorting (`События без времени (вне хронологии)`), never given a made-up position. Times of day carry the calendar date when they fall on another day than the snapshot.
- **Per-question waits versus the reported total**: `waits.owner_decision_wait_ms` stays the de-overlapped union shown in `Ожидание: решения`. The wait of a question is shown exactly once—on its answer mark for an answered question, in the list of open questions (`Открыты на снимок`) for an open one—and is never summed into the total; each question contributes once to the summed waits, whichever of its events are shown. The wait of an open question is measured to the snapshot the questions were read with, never from the wall clock. The union of the waits is compared in the daemon's arithmetic: truncated to milliseconds once as a whole, exactly like `store.unionDurationMS`, so separate waits keep their fractions of a millisecond (two disjoint waits of 1000.6 ms are 2001 ms). A positive overlap shorter than a millisecond is shown as `<1 мс`. The report states how the waits relate to the total only when the loaded history is complete, the questions and the summary belong to one and the same known snapshot, no ask and no answer lies after that snapshot, the counts match `autonomy.owner_decisions_asked`, `owner_decisions_answered`, and `owner_decisions_open_at_end`, and the union reproduces the total exactly: either `перекрытий нет, сумма равна общему ожиданию решений`, or the summed waits together with the overlap that is counted once. The ask and the answer of a question are each checked against the snapshot, as the daemon counts them: an answer given after the snapshot leaves the question answered on screen, but the summary of that snapshot still counts it as open. Otherwise nothing is reconciled and summed waits are not shown: a clipped history is announced explicitly, and the report says that the questions are newer than the summary's snapshot (with both sets of counts and the hint to refresh), that the questions disagree with the summary, that the summary is unavailable, that the snapshot of the questions is unknown, or that the two snapshots differ. Questions asked after the snapshot are listed separately as not yet known to the summary. A request without decisions states `Вопросов владельцу в этом запросе не задавали.`, which is distinct from a section that is still loading or failed to load.
- **Questions without an ask time and older question snapshots**: a question whose recorded ask time is missing or unusable takes part in the status counts of the loaded records (`с ответом` / `открыто`, with `без времени запроса: N`) and, while unanswered, in the list of open questions with `ожидание н/д`; its answer, when it has a usable time, is still placed in the timeline. Such a question is never bound to the snapshot and never reconciled with the summary. An answer without a usable time, including one recorded before its question, yields an unknown wait instead of an estimate. The questions are read together with the summary and bound to the snapshot of `stats request` that preceded the read. Only that snapshot may date an open question: `stats reviews` is read after the decisions, so its snapshot is never used, and without a preceding snapshot the wait of an open question stays `н/д`. When the summary moves on while the questions stay behind—typically after a failed `requests decisions` refresh—the retained list may already be outdated, so the wait of an open question is left at the snapshot of the questions and is not extended to the newer one; the report names both snapshots, shows the count divergence when the statuses disagree, and says that the answer may already have been given.
- **Zero vs missing vs incomplete vs overflow**: exact zeros (`0`, `0с`) are distinct from missing/unknown data (`н/д`, e.g., reconciled turns, legacy pre-v21 rounds, `pending`/`running`/`error`/`interrupted` `gating_count`, missing `started_at`, or `unknown_block_intervals > 0`), partial/degraded coverage (`неполн.` with `reported/total` or `status: partial`), and `int64` overflow (`переполн.`). Positive sub-second durations render in milliseconds (`мс`) rather than collapsing to `0с`.
- **Independent failure isolation and long-session safety**: if `stats reviews` fails, the main `stats request` summary stays visible and only the review section reports an error (and vice versa, including rejecting empty `{}` or missing/null required numeric sections without synthesizing zeros); transient refresh errors retain previously loaded data with a stale warning. A failed `requests decisions` read is isolated the same way: the summary and the review timeline stay visible, the question section reports its own error under its own retry budget (never bypassed by another section's live polling), and a completed report whose questions are not loaded, failed, stale, or bound to another snapshot than the summary is never cached as settled, so reopening reads it again. Error retries are tracked independently per failed section and capped at 3 total automatic attempts (initial read plus 2 backed-off retries) per unchanged request state, with `r` retrying immediately. Separately from error retries, while the report is visible for an unfinished request or a `done` request with open turns or active review rounds—and likewise while `ViewRequest` is visible with an open ACP turn or settling `done` metrics (querying only `stats request`, never `stats reviews` or overview's summed `ActiveMS`)—healthy time-dependent sections refresh on a bounded periodic cadence (`10s` by default) without consuming error retry budget or bypassing an exhausted section's error cap, pausing when hidden or closed and stopping once settled (`done` with zero open/running turns and zero active rounds) with bounded caching across ticks and reopens. Questions follow that cadence while the request is unfinished, since decisions can no longer be asked or answered once it is `done`, and while a `done` request still settles (a closing ACP turn keeps moving its `stats request` snapshot), read together with `stats request` so they never lag a tick behind the summary; once the report has settled they are re-read only until they belong to the same snapshot as `stats request`.

### Per-card comparison (read-only)

Open **«Сравнение карточек»** from **«Время и ревью»** (`ViewRequestReport`) with `c` or `Enter`, and press `Esc` or `Backspace` to return to «Время и ревью» preserving scroll position. The comparison uses only request-level aggregates from `GET /v1/stats/requests/{id}` (`cards[]`, reusing settled done report cache) and bounded card titles from `GET /acp/v1/requests/{id}/cards`—it never polls per-card detail endpoints (`stats task` or `transitions`) in the background:

- **Per-card metrics and non-attribution**: displays each card's sanitized title (or `карточка <ShortID>` if titles are unavailable or bounded out), Russian stage, dependency wait (`dependency_wait_in_period` with dependency count when non-empty), queue wait (`queue_time_in_period`), developer active wall-clock time (`developer_effort.wall_clock_active_ms`, plus summed/open-turn indicators when applicable), card review-stage duration (`stage_time.review`, explicitly labeled `Ревью карточки` and kept separate from request-level `revmux`), returns (`quality.rework_returns` total and `quality.review_returns` from review), and developer tokens (`usage.total_tokens` with turn coverage). Coordinator effort and final `revmux` rounds stay at the request level and are never distributed across cards.
- **Separate developer leaders with coverage awareness**: highlights the developer active-time leader (`[макс. время]`) and developer token leader (`[макс. токены]`) independently, qualifying leaders (`*` / coverage note) whenever any card has partial, unknown, unavailable, or overflow data rather than fabricating an unconditional maximum.
- **Zero vs incomplete vs unknown vs unavailable**: distinguishes exact zeros (`0с`, `0 (1/1 ход.)`, `— (0 ход.)`, `всего 0 (с ревью 0)`), partial coverage (`неполн.`), unknown intervals/turns (`неизв.`), unavailable sections (`н/д`, rejecting missing/null `cards` rather than showing an empty list), and `int64` token overflow (`переполн.`).
- **Selection, scroll, and resilience**: preserves the selected card by `card_id` and scroll offset across refreshes (and scrolls within tall cards on narrow/short terminals before advancing selection so all metrics remain reachable by keyboard), isolates `/cards` title failures from `stats request` metrics (each capped at 3 total automatic attempts—initial read plus 2 backed-off retries—per unchanged request state, resetting on manual `r` or reopening the view), drops stale/out-of-order responses, pauses live polling when hidden behind `?` help, caches settled completed requests, and wraps cleanly on narrow terminals while redacting owner secrets and terminal escapes.

### Per-card history (read-only)

Open **«История карточки»** from **«Сравнение карточек»** (`ViewCardCompare`) by pressing `Enter` on any selected card (including in a single-card request), and press `Esc` or `Backspace` to return to card comparison with the selected `card_id` and scroll offset preserved. Per-card details are fetched strictly on demand for the currently opened card via existing authenticated owner endpoints `GET /v1/stats/tasks/{card}?request_id={request}` (`artelctl stats task`) and bounded paginated `GET /acp/v1/requests/{id}/cards/{card}/transitions` (`artelctl requests transitions`, up to 8 pages of 50 transitions with page-size backoff on oversized responses and an explicit clipping banner when history exceeds the window):

- **Stages, durations, returns, reopens, and unfinished intervals**: displays card lifecycle duration (`lead_time_ms` or ongoing `open_elapsed_ms` marked as an unfinished interval), dependencies, queue and dependency wait, developer active effort and tokens (keeping coordinator and final `revmux` strictly at request level), per-stage totals (`stage_time` with `Ревью карточки` separated from `revmux` and active stages marked `идёт сейчас`, continuous across in-stage `review_flow_v1` actions), review submissions, rework/review returns, legacy reopens from `done` (`done -> development`), and the chronological transition list with structured `action` tags (`submit`, `resubmit`, `accept`, `rework`, `dependency_invalidated`, `stage_advance`, `approve_consultation`, `close_done`) and per-interval durations (including the initial stage when `created_at` is known, and the current ongoing stage interval up to `window.as_of` when not clipped).
- **Verified revisions without speculation**: lists only revisions recorded on transitions that accepted or advanced the card (`action` in `accept`/`close_done` in `review_flow_v1`, or entering `testing`/`pull_request`/`release`/`done` in legacy), marking earlier verified revisions when later returned, invalidated (`dependency_invalidated`), or reopened; candidate revisions submitted via `submit`/`resubmit` (or legacy `to = review`) stay labeled `(кандидат)` on the transition entry and are never reported as verified revisions. Post-close comparison handles the expected difference between pre-close `Result.cards[].version` and the final `done` `Card.version` without reporting false snapshot disagreement.
- **Independent errors, live refresh, and safety**: isolates `stats task` and `transitions` failures (rejecting empty/partial JSON rather than synthesizing zeros, retaining prior data with stale warnings, and capping automatic reads independently at 3 total attempts—initial read plus 2 backed-off retries—per unchanged state, resetting on manual `r` or reopening the view), refreshes unfinished or settling cards on the bounded live cadence while pausing behind `?` help, caches settled completed cards only when both the request and card are settled `done` without clipping, drops stale/out-of-order responses when switching cards, wraps cleanly on narrow terminals, and redacts owner secrets and terminal escapes.

### Agent time and token comparison (read-only)

Open **«Сравнение агентов»** from **«Время и ревью»** (`ViewRequestReport`) with `a`, refresh manually with `r`, and press `Esc` or `Backspace` to return to «Время и ревью» with scroll position and context preserved (leaving `c`/`Enter` card comparison and per-card history unchanged). The view is strictly read-only and queries existing authenticated owner endpoints on demand for that single selected request only—never per overview row—combining `GET /v1/stats/agents?request_id={id}` (`artelctl stats agents --request`), `GET /v1/stats/requests/{id}` (`artelctl stats request`), and `GET /v1/stats/requests/{id}/reviews` (`artelctl stats reviews`, reusing settled completed report caches when not forced):

- **Separated timing, phases, token types, and `revmux`**: separates request elapsed duration (`flow.lead_time_ms` / `flow.open_elapsed_ms`) from active ACP agent wall-clock duration (`totals.effort.wall_clock_active_ms`) and summed ACP turn duration (`totals.effort.total_ms`, used as the additive denominator for time shares), prompted work vs setup (`prompt_ms` / `setup_ms` and `prompted_turns` vs `setup_only_attempts`), ACP turns vs adapter-reported `model_calls` (never substituting `acp_turns` for `model_calls`), token kinds (`total`, `input`, `output`, `cached_read`, `cached_write`, and `thought` when reported), adapter-reported `cost` by currency (never fabricating cost from tokens), and external `revmux` duration/tokens (kept strictly outside ACP agent shares).
- **Role and profile/model shares with explicit completeness**: shows coordinator and developer role shares alongside every `(role, adapter, profile_key, configured_model, configured_level)` slice from `stats agents --request`. Unknown durations, missing token counters, and `int64` overflows are never rendered as `0` or `0%`; whenever any turn lacks duration or token data, shares explicitly state that they are calculated over known/reported turns only (`по изв.` / `от учт.` with `reported/total ход.`) alongside a completeness basis line.
- **Reliably attributed retries and recoveries**: displays turn-attributed automatic setup retries (`automatic_setup_retries`), automatic setup requeues (`automatic_setup_requeues`), confirmed owner turn unblocks (`confirmed_owner_unblocks`), and post-failure follow-up turns per role and per profile/model slice, while keeping request-level owner channel recoveries and owner decisions (`autonomy`) explicitly at the request level.
- **Failure isolation, staleness, and narrow screens**: validates raw JSON against empty/partial responses so missing sections never synthesize zeros, isolates `stats agents`, `stats request`, and `stats reviews` failures (retaining prior data with stale warnings on refresh failures and capping automatic retries independently at 3 attempts per unchanged request state, reset by `r` or reopening), pauses live polling behind `?` help, stops polling and caches once settled `done` with coherent snapshots, drops stale/out-of-order responses, wraps all lines cleanly on narrow terminals, and redacts owner secrets and terminal escape sequences.

### Acceptance and assistance overview (read-only)

Open **«Приёмка и помощь»** from **«Время и ревью»** (`ViewRequestReport`) with `p`, refresh manually with `r`, and press `Esc` or `Backspace` to return to «Время и ревью» with scroll position and context preserved (leaving `c`/`Enter` card comparison, per-card history, and `a` agent comparison unchanged). The screen is strictly read-only and queries existing published authenticated owner endpoints on demand for that single selected request only—never per overview row: `GET /v1/stats/requests/{id}` (`artelctl stats request`), `GET /v1/stats/requests/{id}/reviews` (`artelctl stats reviews`), and bounded request history only when needed against fresh usable metrics (`GET /acp/v1/requests/{id}/cards` for card titles when cards or active blockers exist, `GET /acp/v1/requests/{id}/cards/{card}/transitions` only for cards whose `rework_returns` exceed `review_returns`, `GET /acp/v1/requests/{id}/decisions` only when owner decisions exist, and `GET /acp/v1/requests/{id}/reviews` only when the coordinator is actively blocked to resolve review `stop_reason` and latest review details):

- **Separate card acceptance vs final review (`revmux` and `coordinator` modes)**: shows first-pass accepted cards (`first_pass_accepted_cards / reviewed_completed_cards` with rate when reviewed completed cards exist, plus unreviewed completed and open card counts), review submissions, review returns (`rework` from `review` or legacy `review -> development`), total rework returns, exact reopens from `done` (`done -> development`, kept distinct from `testing|pull_request|release` post-review rework via bounded transitions, or marked `н/д` with any confirmed lower bound when transitions fail, clip, disagree with `stats request`, or hit the read cap), and the named cards that were returned or reopened. Final request review is displayed in its own section from `stats reviews`, explicitly distinguishing `coordinator` mode (`review_required = false`, where `revmux` is not required) from mandatory `revmux` mode (`passed` with confirmed `gate_passed`, `failed`, `degraded`, `error`, `interrupted`, `pending`/`running`, or `0` rounds). Before request closure or whenever `stats request` and `stats reviews` disagree on request state, a `passed` round is shown as the latest recorded round without final approval (handling state disagreement before outdatedness and requiring `stats request`'s `window.as_of` to be strictly after the round anchor before treating open cards as proof that the round became outdated, reporting unconfirmed chronology otherwise, while still marking proven post-round open cards, completions, or transitions as outdated); once both snapshots agree on `done` with no active review round, the confirmed `passed` final review verdict is shown even while the coordinator's closing ACP turn is still settling (keeping settling warnings, autonomy caveats, live polling, and cache deferral active until `OpenTurns` reaches `0`); incomplete or duplicate round lists never produce a confident verdict.
- **Owner-credential records vs proven human participation**: displays request-level `autonomy` completion flags (`completed_without_recorded_owner_help`, `decision_free`, `confirmed_recovery_free`, distinguishing `done` requests with a missing flag from unfinished requests), owner-authenticated decisions (`request_decisions`, with bounded decision summaries and `live.waiting_for_owner` fallback when detailed history is unloaded or unavailable), and owner-authored channel messages (`owner_messages`, `confirmed_operational_recoveries`, `other_owner_contact_messages`) alongside confirmed ACP turn unblocks (`confirmed_owner_unblocks`, `follow_up_after_owner_unblock`) while explicitly stating that owner credentials alone do not prove human participation. Automatic daemon setup retries (`automatic_setup_retries`) and daemon-restart requeues (`automatic_setup_requeues`) are shown separately from owner recoveries, together with per-role/profile recovery locations from `stats request`'s `agents[]` (rejecting missing per-agent recovery counters without synthesizing zeros while keeping the request-level summary intact).
- **Simultaneous blockers and `external_completion` without delivery claims**: active blockers (`live.blocked`) remain prominently visible alongside any recorded `external_completion` (full claimed Git SHA wrapped cleanly on narrow terminals, declared `assistance_source`, server `observed.recorded_at`, and `observed.recorded_by_credential: "owner"`). For a blocked coordinator, the screen resolves whether a newer blocking `revmux` round superseded an older unblocked ACP turn fallback (using `resolveBlockerTarget` with latest review metadata and timestamps from bounded `/reviews` or `stats reviews` without inventing `stop_reason` from round numbers), suppressing stale ACP diagnostics/start time/duration when review blocking is confirmed while preserving reverse-order ACP blocks, developer blockers, and explicit caveats when review data is incomplete or stale. A recorded `external_completion` never clears a blocker, never closes the request, and is never presented as proof of delivery or autonomous acceptance; conversely, its absence is reported as `не зарегистрирована` without claiming proof that no external help occurred.
- **Cache policy, staleness, failure isolation, and narrow screens**: validates raw JSON so empty `{}` payloads, omitted or malformed `external_completion`, or missing `live.blocked`/`autonomy`/`reliability` fields are rejected instead of rendering zeros or "no help"; marks unfinished requests as preliminary (`н/д (запрос не завершён)`); qualifies stale or disagreeing snapshots so they never look like confirmed autonomous acceptance; preserves previously loaded history and metadata with stale markers when `stats request` fails on `r` and skips dependent history reads until metrics recover; isolates `stats request`, `stats reviews`, and bounded history failures with independent retry budgets (up to 3 total attempts per unchanged state—never bypassed by live metrics polling—reset by state changes, `r`, or reopening); pauses live polling behind `?` help and stops polling once settled `done`; caches settled `done` views, reusing settled `reviews` and consistent history on reopen while re-reading `stats request` whenever no immutable `external_completion` was cached yet so a post-closure `external_completion` appears on reopen without pressing `r`; wraps cleanly on narrow terminals (`40`–`80` cols), and redacts owner secrets and terminal escapes.

Untrusted text from daemon responses is sanitized against ANSI CSI/OSC/DCS/ESC, C0/C1 control, and BiDi override sequences before rendering; decision options and recommendations that differ only by whitespace or control characters are displayed in unambiguous quoted form with an explicit `[рекомендовано]` marker. Request, card, decision, channel, transition, and review reads use bounded pages with advancing cursors and automatic page-size backoff on oversized responses.

Run isolated PTY end-to-end acceptance (no live agents or global settings) with `make test-tui-e2e`.

## Implementation map and invariants

- `cmd/arteld` opens the store and starts workers for projects listed in its ACP config (handling standalone `-h`/`--help`/`--version` before daemon discovery/SQLite/listen). `cmd/artel` is the unified owner CLI (`run`, `status`, `diff`, `accept`, `rework`, `retry`) that embeds `internal/tui` directly when invoked without a subcommand. `cmd/artelctl` sends owner or assignment-scoped operations over HTTP, including owner-only `artelctl projects register|list|readiness` (`cmd/artelctl/projects.go`). `cmd/arteltui` (`internal/tui`) is a standalone Russian TUI over authenticated loopback HTTP (`GET` + bounded `/acp/v1/stream` SSE wakeups) that is strictly read-only by default, permits confirmed owner mutation `POST`s only when explicitly started with `--write`, and keeps zero direct SQLite coupling. `cmd/artel-efficiency` (`internal/efficiency`) is a standalone offline read-only analyzer over saved `artelctl stats` / `requests reviews|transitions` JSON reports and summary tables with zero daemon, SQLite, HTTP, or credential coupling.
- `internal/app/project_readiness.go`: performs read-only owner project listing (`GET /v1/projects`) and non-executing local readiness diagnostics (`GET /v1/projects/{id}/readiness`) separating declared configuration, local Git/ACP/`revmux` checks, `unverified` conditions, and the local delivery boundary without leaking paths, config contents, or secrets.
- `internal/app/acp.go`, `internal/app/research.go`, `internal/app/request_research.go`, `internal/app/research_policy.go`, `internal/app/project_attach.go`, `internal/app/review.go`, `internal/app/workspaces.go`, `internal/worktree` (including `internal/worktree/research.go` and bounded read-only worktree path observation in `internal/worktree/activity.go`), `internal/revmuxrun`: run up to `max_concurrent_requests` (default `1`, max `8`) worker slots per configured project backed by unified fair ACP, `revmux`, acceptance check, and `request_research` claiming (`store.ClaimProjectWork`) with strict single-executor exclusivity per request, shared root capacity across re-registrations (accounting for active `background_operations` slots and restart/unserviced startup recovery in `internal/store/background_operations.go` and `internal/store/plan_approval.go`), live project attachment (`project_acp_bindings`), serialize per-request Git branch and linked worktree preparation and verified review tip-locked commits (`<canonical-data-dir>.worktrees/<request-id>`, `artel/request/<request-id>`), run read-only native research via `internal/app/research.go` (only for requests explicitly created with `require_plan_approval: true`; ordinary requests never auto-invoke research) using ephemeral detached worktrees with Linux process supervision and trusted native sandbox policy, verify checkout filesystem/admin identity and commit ancestry, execute isolated `revmux` rounds under `<canonical-data-dir>.reviews`, and run turns via `internal/acp` in the request checkout. Request, workspace binding, card, channel, decision, `request_reviews`, `project_acp_bindings`, `request_plan_proposals`, `request_research_attempts`, and `background_operations` records in `internal/store` persist across adapter processes.
- `internal/local`: private XDG paths/overrides, credential checks and lifetime
  data-directory lock. Only numeric IPv4 loopback is accepted. No remote mode.
- `internal/domain`, `internal/app`, `internal/store`, `internal/requestevents`, `internal/notifications`, `internal/callbacks`, `internal/blockreactions`: validation and transactional
  SQLite ownership (schema v42, adding additive `merge_train_items`, `merge_train_attempts`, `merge_train_intents`, `merge_train_revisions`, and `merge_train_ref_intents` with partial unique queue/intent fencing in `migrateMergeTrainV42` after schema v41 `migrateRequestPlanApprovalV41` adding `request_plan_proposals`, `request_research_attempts`, `plan_*` `request_events`, and `'rejected'` index coverage, schema v40 `migrateContinuationsAndCleanupV40` adding `request_continuations`, `worktree_cleanup_receipts`, `worktree_cleanup_intents`, and FK-safe `request_workspaces` cleanup states, schema v39 `migrateAcceptanceChecksV39` adding `request_acceptance_criteria`/`request_acceptance_runs`/`request_acceptance_waivers`/`request_acceptance_block_resolutions` and FK-safe `block_reactions` rebuild, schema v38 `migrateACPHandoffV38` adding `acp_claim_receipts`/`acp_turn_starts`/`acp_handoff_fact_messages`, schema v37 `migrateFlowV37` adding empty `flow_project_calendars`/`flow_units`/`flow_attempts`/`flow_checks` without historical backfill, schema v36 `migrateReviewFlowV36` for `review_flow_v1` in-stage review actions and intermediate card acceptance, and the strict fail-closed v34 → v35 legacy epic compatibility gate `ErrIncompatibleLegacyEpicData` in `internal/store/legacy_epic_migrations.go` archiving eligible unlinked `(request_id, project_id, epic_key)` values once into `legacy_request_epic_keys` over v33 `project_acp_bindings` and v32 `acp_turns` activity columns `activity_kind`/`activity_status`/`activity_observed_at`, with overview, flow metrics, and downstream tasks kanban read projections in `internal/store/overview.go`, `internal/store/flow_metrics.go`, and `internal/store/kanban.go`, overview indexes, per-round review metrics, delivery groups, shared `background_operations`, durable `request_events`, client-agnostic `request_notifications` / bindings / attempts, isolated opt-in `block_reaction_bindings` / `block_reactions` / `block_reaction_attempts`, [initiator callbacks](architecture/20261215-initiator-callback-receiver.md) with bindings and attempts, and [delivery boundaries](architecture/delivery-boundaries.md) `project_delivery_policies` / `request_delivery_policies` / `request_deliveries` / `request_delivery_attempts` alongside request and manual `domain.Task` store state). Immediate transactions commit mutation, event and receipt
  together. CAS protects task/project/queue/binding/notification/reaction versions; no-op does not append events.
  WAL/FULL and versioned migrations preserve confirmed state across restarts;
  incompatible databases fail instead of being recreated. The old bot database format is outside the migration path.
- `internal/api` (including owner-only read-only kanban handlers in `internal/api/kanban.go`), `api/openapi.yaml`: authenticated CRUD/snapshot/history/SSE.
  Browser Origins, unsafe Hosts, unknown fields and oversized payloads are rejected.
  Pinned kin-openapi tests check all operations. Database identity scopes cursors.
- `tests/e2e` checks recovery against a real daemon, CLI, authenticated HTTP, temporary Pi processes and deterministic ACP adapters.

The manual task queue is separate from ACP scheduling. Its replacement is atomic and only contains queued/backlog tasks of one active
project. Only the first queued task can start; at most one task is in progress.
Archive requires no queued/in-progress tasks; archived objects are read-only.
Root paths are canonical and unique among active projects; no Git/scanning runs.
Manual completion means only the owner marked it complete, never verified work.

For an uncertain mutation, retry with its original idempotency key and payload. After a version conflict, reread the resource before issuing another edit. See the README for wire limits and audit pagination.

### Flow metrics and delivery accounting (v37, isolated CLI)

Owner-only flow accounting uses `artelctl flow` and `artelctl stats flow` without invoking Git, running commands, or touching existing database history (for a clean pilot start on schema v37, back up the existing `--data-dir` and `--token-file` and start `arteld` with a new private data directory; Artel provides no destructive delete command, and pre-v37 binaries fail closed on v37 databases):

- Create a target-branch flow unit (first unit pins the project IANA timezone, default `UTC`):
  `artelctl requests create --project "$PROJECT_ID" --goal "Ship feature" --flow-target main --flow-timezone Asia/Yekaterinburg`
- Link a follow-up attempt after a terminal attempt (`done` awaiting branch or `closed_external`):
  `artelctl requests create --project "$PROJECT_ID" --goal "Fix CI" --flow-previous-request "$PREV_REQ_ID"`
- Register external checks (`pre_mr|ci|other`, accounting-only):
  `artelctl flow check-start --unit "$UNIT_ID" --request "$REQ_ID" --kind ci --attempt 1 --base-revision "$BASE_SHA" --head-revision "$HEAD_SHA"`
  `artelctl flow check-finish --unit "$UNIT_ID" --check "$CHECK_ID" --outcome passed`
- Confirm target-branch delivery (explicit owner attestation, never Git-verified by Artel) or cancel accounting only:
  `artelctl flow confirm --unit "$UNIT_ID" --request "$REQ_ID" --revision "$ACCEPTED_SHA" --delivered-at "2026-12-25T10:10:00Z" --target-branch main --target-revision "$MERGE_SHA"`
  `artelctl flow cancel --unit "$UNIT_ID" --request "$REQ_ID" --reason "Cancelled commitment accounting"`
- Read single-snapshot flow summary, paginated lists, and unit history:
  `artelctl stats flow --project "$PROJECT_ID" --bucket day --list wip`
  `artelctl stats flow --project "$PROJECT_ID" --snapshot "$SNAPSHOT_ID" --unit "$UNIT_ID"`

## Delivery and remaining acceptance

For the private pilot, build from the checkout with `make build`. Run `build/bin/arteld` in the foreground and use `build/bin/artelctl` from a second shell. Manual Pi observation requires the separately built extension and a compatible Pi. An ACP role uses the adapter configured for that project.

Run `make check` locally for full acceptance. The Go CI job checks formatting, lint, tests, races and compilation. Publication, installation and deployment require the owner's separate decision.
The ACP pilot schedules local request assignments. External passive notifications currently target `agterm` strictly in local `notify_only` mode via `artelctl notifications receive` (opaque signals via `agtermctl notify --target`, zero sensitive text in argv/banners/logs, exit `0` records `queued` rather than seen/confirmed, and live-session pilot evaluation remains separate). Terminal-independent block reaction (Epic 4a) runs opt-in scoped external agents via `artelctl block-reactions bind|agent|list|show|resolve|revoke` using deterministic advisory analysis over typed cause metadata (`make test-block-reactions-e2e`), without mutating underlying request work or bypassing `revmux` limits; live-pilot evaluation remains separate. Remote access, automatic MR verification and deployment remain outside the implemented contract.
Events/receipts are not pruned; snapshots are complete with a 32 MiB limit, and
mutations currently load/persist the full store snapshot: this is not a large-scale
or hardware-failure durability guarantee. External legacy installations/volumes
remain untouched.
