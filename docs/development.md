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
- Full acceptance: `make check` (lint, Go and Python tests, race, build, observer lint/typecheck/
  unit/public SDK/PTY, service/CLI recovery, ACP request, stats, notifications, callbacks, block-reactions, and TUI PTY E2E acceptance).
- Before commit: `git diff --check`, content review and secret/privacy review.

`make test` includes documentation/CLI smoke tests. Tests build their own daemon
and CLI and execute the marked examples below against private temporary paths.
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
`go mod verify` and `make check`. A diff that touches research isolation,
its dependencies, CI or the validation scripts also requires both research
VM boots. Deletions and either side of a rename count. If the base is missing
or the diff cannot be verified, both boots are required.

To run just module verification and both boots on a clean HEAD, use this
command.

```sh
bash scripts/pre-mr --vm-only
```

The VM checks require Linux amd64, rootless Podman with crun, read/write access
to `/dev/kvm` and `readelf`. On the host the command builds two static test
binaries and packages the fixtures. Podman reuses the GitHub CI Dockerfile
and its verified kernel with `--http-proxy=false --layers`. QEMU uses KVM
with the host CPU and runs without a network or elevated capabilities.

The first boot (`supported`) requires Landlock ABI 9 or later and a PASS for
each selected ACP and app research test (including
`TestEpicResearchQueueLiveLandlockAdapter` covering the queued coordinator
research adapter path under real Landlock). The second boot (`unavailable`)
disables Landlock (`ARTEL_CI_NO_LANDLOCK=1`) and requires the named tests
that prove fail-closed refusal before adapter startup:
`TestRunResearchFailsClosedBeforeStartWhenIsolationUnavailable/preflight_probe_unavailable`
in `internal/acp`, `TestResearchExecutorIsolationFailureBlocksBeforeStart` in
`internal/app`, and `TestEpicResearchQueueLiveLandlockAdapter` in `internal/app`
(exercising its `isolation_unavailable` branch when Landlock is disabled),
plus `TestEpicResearchQueueLiveNativeAdapter` with a local ACP fixture. Both
boots require a successful log capture, their own single success marker and the
expected QEMU exit status. On hosts without Landlock ABI 9, `make test-acp-e2e`
independently verifies fail-closed `isolation_unavailable` refusal before
enqueueing (with zero attempts created and manual `propose` remaining usable),
while on supported Linux hosts it verifies the full live-Landlock coordinator
research e2e journey.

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
and your bindings on the updated pair. The operating system releases the
locks when the process exits. Leave the lock files in place.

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

`make test-acp-e2e` builds the service and CLI and exercises them with two local fixture profiles, a temporary fake `revmux`, temporary Git repositories and private homes. It covers the full owner CLI onboarding path (`artelctl projects register` for both `coordinator` and `--review-mode revmux`, `projects list --root` ID lookup without `snapshot`, non-executing `projects readiness --project` exit `3` / `ready=false` before `--acp-config` and exit `0` / `ready=true` after daemon restart with zero adapter/revmux launches before `requests create`, zero config-secret leakage, and rejection of agent grants), real developer-coordinator dialogue and a review return, the corrected commit, a daemon killed during submission, owner choices while independent requests take the project's slot, coordinator/developer autonomy scenarios (an unambiguous single-card agreed CLI request finishing in three turns without an artificial clarification exchange or owner pause, plus a substantive public-behavior choice that waits without blocking ready work, continues on owner answer, splits dependent cards, and reuses the confirmed decision across the dependent card without a second `ask` while recording the rationale in the channel), selective pre-implementation planning consultation (a complex request where the coordinator creates a `planned` card with `--consultation`, asks a risk question through the channel, core blocks premature `planned -> development` and developer self-approval while the developer inspects the repository and replies cleanly without a false block, the coordinator revises the card decision and authorizes development via `approve-card`, and the developer then implements the revised plan while the ordinary direct path still completes in three turns without consultation), bounded pre-prompt transient setup retry recovery across both roles (single prompt delivery without restart or false `work_blocked`, queue fairness while waiting in `setup_retry_backoff`, durable retry budget across daemon restart, exhaustion into one `work_blocked`, HTTP `401` rejection of stale per-claim grants, immediate blocking on permanent config errors, and zero auto-retry on post-prompt timeout), isolated per-request worktrees across interleaved A/B requests editing the same file over a daemon restart while keeping dirty owner edits untouched, retained branches and results, unsplit role `profile_key` metrics, workspace loss without directory recreation or blind adapter retries across restart, and mandatory `revmux` review (three cards plus an integration commit reviewed in one `hybrid` minor-only exit-1 run, a `major` finding returning a card from `done` to `development` and confirming with `hybrid-final`, an explicit `--retry-of` after a `degraded` report, CLI role boundaries, and `review_required` visibility), and per-project parallel request scheduling (a single project with `max_concurrent_requests: 2` and three independent requests proving overlapping active turns in project metrics, third-request queueing and takeover on owner decision wait, hard-restart recovery with zero duplicate work and strict isolation of worktrees/branches/channels/decisions/events/notifications/results, plus zero ACP/`revmux` overlap under default limit `1`), and isolated coordinator epic research (`artelctl epic-goals research` through the shared background-operations queue, live Landlock ABI >= 9 proposal generation v1 → owner `changes_requested` → causal v2 → single approval materializing dependent requests where B waits for A, restart recovery across missing ACP/coordinator profile, failure recovery alongside independent requests, and fail-closed `isolation_unavailable` refusal preserving manual `propose` on hosts without Landlock). This target runs as part of `make check`. It requires Git and the base toolchain. The live adapter versions and negotiated settings are recorded in the [profile experiment](experiments/acp-first-request/README.md).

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
  - If a refresh cannot inspect a bound repository, the worker pool pauses new claims for that project. It retries only unavailable identities with bounded Git probes and exponential backoff from 500 ms to 30 s. Restoration requires a matching live repository, current durable binding and trusted catalog. Receipt replay and background recovery use the same bounded Git inspection policy. Active turns keep their existing slots. Already claimed research can continue during a temporary inspection failure only after independently rechecking the live repository, durable binding and launch policy at setup, before launch and before sending the prompt. At startup, a catalog-verified binding awaiting Git inspection retains queued research and any configured pending reviews. It cannot claim work before the check succeeds. Archiving a bound project with a matching reviewer pauses pending rounds across restart. Unarchiving makes the same round eligible after verification. Both ACP and revmux recheck registration and the durable binding after workspace preparation. The ACP prompt transaction rejects an assignment if its registered root has changed since the claim. Revmux checks daemon admission and the binding again before each subprocess. While the registered root differs from the binding, creating a request or approving an epic that creates new requests returns a conflict. Restore the root before retrying with the same key. Workers also check the registered root in the claim transaction. An incompatible root pauses assignments and pending review rounds, including across restart when the named reviewer still matches. Research rechecks the registration after inspecting the checkout and launch policy.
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

The config must be an owner-owned 0600 regular file under a 0700 parent, with an absolute path free of symlinks. Supply absolute executable paths and existing canonical workspace and home paths. agy uses its advertised default level for Neon. Each adapter must confirm its configured `model`, any explicit `level`, and any explicit `options` (up to 16 distinct ACP `select` `configOptions`, such as `mode`) before a prompt; unadvertised values, silent model substitution, or reverted options fail closed before `session/prompt`. Configure the adapter's own noninteractive project permissions for local Git, workspace edits, reading its assignment file and calling `artelctl` on loopback. The ACP client cancels interactive permission requests. The daemon issues a private assignment file on each turn and gives the adapter its path and endpoint.

**agy в автономной работе.** При создании профиля координатора или разработчика
`artelctl init` сохраняет `--sandbox` и опцию ACP `mode=auto`. После выбора модели
и уровня Artel проверяет, что адаптер подтвердил режим. Если Auto недоступен,
ход остановится до передачи задания. В Auto сам agy разрешает безопасные команды
и правки в рабочей копии. Запросы на ручное разрешение по-прежнему отменяются.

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
- **Owner-only and non-executing pre-write checks:** agent grants are rejected (HTTP `401`); commands, paths, or permissions cannot be injected from a repository or API payload. Before writing to SQLite, `arteld` verifies the canonical root, Git repository identity (`repo_common_dir`, `object_format`), committed `HEAD`, and a unified multi-root repository boundary set (canonical root, Git common directory, main checkout, and all linked worktrees, including configured/resolved paths and symlink hops) across daemon/worktree/reviews/grant paths, ordinary role `HOME`s, planning skill files, launch dependencies (`VerifyRoleLaunch`), `revmux` review paths (`binary`, `config_dir`, `home`, `path_dirs`, `agy_bin`, `reviews` root), `native` research (`HOME`, `policy_file`, and `ValidateResearchLaunch` with `BlockedLaunchPaths` separate from research `DeniedPaths`), `landlock` coordinator `HOME` and launch dependencies (`ValidateResearchLaunch` with `BlockedLaunchPaths`, preserving the existing Landlock allow-list, `DeniedPaths`, and policy), delivery checks (`resolveVerifiedCheckExecutable`), and—when `--research` is explicitly selected—host research supervision (both `native` and `landlock`) and Landlock isolation (`landlock` only). `projects readiness` and final pre-grant/pre-launch checks re-verify the live worktree boundary set directly before issuing credentials or launching roles, `revmux` (passing live boundary roots in `ProtectedRoots`), `native` or `landlock` research, or delivery checks; `landlock` allow-list/policy and statically configured legacy `--acp-config` role-binary contracts remain unchanged. After SQLite commit, `attach` confirms the exact binding is active in the published runtime snapshot and returns a retryable HTTP `503` (preserving the idempotency receipt for `--request-id` retry) instead of a false `201` if the checkout disappears or changes before activation.
- **Fail-closed bindings and isolation:** SQLite persists only versioned profile references and Git identity (no commands or secrets). On restart or pre-dispatch, a missing or modified catalog profile or changed Git repository identity fails closed for that project without silent substitution and without stopping healthy neighbors.
- **No in-place rebind or implicit queue wakeup:** statically configured projects and already-bound projects cannot be rebound via `attach`; attaching an existing unbound project is rejected if it has open requests, pending/active assignments, reviews, or background operations (finished `done`/`closed_external` history is permitted and is never woken).
- **Shared limits and optional research:** per-project and shared-Git-database concurrency limits (including linked worktrees) apply jointly across ACP turns, `revmux` reviews, and background research. Research supervision is checked for both `native` and `landlock` modes, while Landlock isolation is required only for `landlock` mode; failure of optional research does not block ordinary ACP requests on the project.
- **Live project updates:** `POST /v1/projects` and `PATCH /v1/projects/{id}` (`root_path` or `archived`) refresh the running daemon's immutable runtime snapshot without restart or global `RecoverACP`.
- **Guided CLI setup (`artelctl init`):** `artelctl init` wraps read-only environment inspection, offline private config preparation, and live attachment (`POST /v1/projects/attach` + `GET /v1/projects/{id}/readiness`) without starting or restarting `arteld` (for read-only preview and owner approval of cross-project waves without starting admission yet, see [Cross-project wave preview and approval (`artelctl waves`)](#cross-project-wave-preview-and-approval-artelctl-waves)).

#### Guided setup and attachment with `artelctl init`

`artelctl init` provides a single non-executing onboarding entrypoint for both humans (readable text output) and automation (`--json` without interactive prompts), paired with the portable operator skill in [skills/artel/SKILL.md](../skills/artel/SKILL.md). Published release `v0.1.0` does not include `artelctl init`; use a compatible build or release containing `init`.

1. **Read-only preview (default, zero side effects):**
   ```sh
   "$ARTELCTL" init --json --root "$REPO" \
     --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN" --data-dir "$ARTEL_DATA"
   ```
   Preview writes no files, starts or restarts no daemon, creates no trial projects/requests/worktrees, and executes zero adapters, models, `research`, or `revmux`. It reports installed Artel binaries, canonical Git root / `HEAD` / object format / worktree and separate-`.git` repository boundaries, available Codex (`codex` + `codex-acp`), Claude Code (`claude-agent-acp`), agy, and Pi (`openma-pi-acp`) adapters verified via `VerifyRoleLaunchWithBlockedPaths`, missing dependencies, `ProbeResearchMode` / `ValidateResearchLaunch` isolation support (`native` sandboxes by default where supported; `--isolation landlock` strictly opt-in without weakening existing policies), recommended mixed or single-agent isolated-session team, and explicit `limitations` / `unverified` items (provider sign-in, credentials, quotas, and model availability are never checked or guessed).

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
   Reuses the running daemon without restart, requires explicit `--approve-attach`, pins verified Git identity (`--expected-head`, `--expected-repo-common-dir`, `--expected-object-format`) and catalog profile versions, and confirms readiness via `GET /v1/projects/{id}/readiness` (separate from provider login/model checks). On a lost response or HTTP `5xx`, add `--replay-only` to the approved command with the original `--request-id`, `--expected-head`, `--expected-repo-common-dir`, `--expected-object-format`, and project selector (`--name`/new-project flags vs `--project <UUID>`). Repeating `init` on an already-configured project reports `status: "already_configured"` without duplicating registrations or weakening `review_mode` or `landlock` isolation.

   With an explicit UUID the CLI first reads owner-only `GET /v1/projects/attach` using the same `Idempotency-Key`. A new UUID goes through the same preflight as an automatically generated UUID. All existing-project submissions pin `expected_project_version`, even with an explicit root. Each invocation uses the verified connection to one database throughout. A new invocation can discover another database. For recovery always use `--apply --approve-attach --replay-only --request-id "$ATTACH_UUID"` together with the original arguments. Without a matching receipt, recovery exits 1 and makes no attachment. Verify the original daemon and reconcile its state before considering a fresh submission. A saved receipt restores the original Git and profile defaults. The CLI then calls `POST /v1/projects/attach?replay_only=true`, which verifies the complete request hash and active binding and cannot create a new binding. A historical receipt alone does not establish readiness. A missing subdirectory can only recover the original root on this read-only path. Use matching CLI and daemon versions for this protocol.

   Exit codes:
   - **Preview (without `--apply`):** `0` when the report is rendered (callers must inspect `blockers` and `missing_inputs` in the output), `2` on invalid CLI flags.
   - **Apply (`--apply`):** `0` (prepared, or attached/configured and ready), `1` (blocker, policy conflict, discovery/auth/API error), `2` (invalid CLI flags, missing input, or missing `--approve-attach`), `3` (live project attached/configured with `readiness.ready=false`, full report on stdout and empty stderr).

#### Cross-project wave preview and approval (`artelctl waves`)

`artelctl waves` is an owner-only CLI (`--token-file`; agent grants are rejected with HTTP `401`) for evaluating cross-project wave specifications and recording atomic, versioned owner decisions without starting admission or launching agents. Output is machine-readable JSON by default (`--json` accepted); `preview`, `create`, `revise`, and `show` also support `--format json|text`.

Every pre-decision composition response (`preview`, `create` under `version`, `revise`, and `show` at both top level, `current_version`, and each `versions[]` entry) carries an `admission` object with `status: "not_started"`, `started: false`, `approval_warning`, and `status_notice`, and `--format text` displays the same warning and status alongside the evaluated projects (including `name`, `project_id` when attached, `repo_common_dir`, `head`, named profile versions or static `inline_role_versions`, review mode, limits, and delivery permissions) and items (including `epic_key`, `expected_base_revision`, `depends_on`, concrete `merge_conditions` revisions/item keys, permissions, limits, and blockers). Approving a wave version authorizes future admission and execution of the listed ready items and project attachments once the wave admission mechanism is enabled; until that mechanism exists, admission has not started and `decide` records only the owner's authorization, audit history, and receipt without attaching projects, enqueuing requests, or starting agents.

**1. Prepare a minimal wave specification for an attached project, preview, persist v1, and inspect before deciding:**

Resolve the attached project's UUID (`$PROJECT`) with `artelctl projects list --root "$REPO"` and write a wave specification file (`WAVE_SPEC="$ARTEL_TMP/wave-v1.json"`). For an already-attached project, the minimal valid JSON requires `title`, a `projects` entry with `key` and `project_id`, and an `items` entry with `key`, `project_key`, and `goal` (to inspect trusted catalog profile versions when specifying new attachments, run `"$ARTELCTL" projects profiles --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN"`):

```sh
PROJECT=$("$ARTELCTL" projects list --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN" --root "$REPO" | jq -er '.items[0].id')
WAVE_SPEC="$ARTEL_TMP/wave-v1.json"
jq -n --arg project "$PROJECT" '{
  title: "Pilot wave 1",
  projects: [{key: "APP", project_id: $project}],
  items: [{key: "APP-1", project_key: "APP", goal: "Prepare release checklist"}]
}' > "$WAVE_SPEC"

# Read-only preview (version 0, not persisted):
"$ARTELCTL" waves preview --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN" \
  --file "$WAVE_SPEC" --format text

# Persist immutable v1 (save CREATE_UUID to recover safely if the response is lost):
CREATE_UUID=$(uuidgen | tr '[:upper:]' '[:lower:]')
WAVE_JSON=$("$ARTELCTL" waves create --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN" \
  --file "$WAVE_SPEC" --request-id "$CREATE_UUID")
WAVE_ID=$(printf '%s\n' "$WAVE_JSON" | jq -r .wave.id)
WAVE_DIGEST=$(printf '%s\n' "$WAVE_JSON" | jq -r .version.digest)

# Inspect persisted v1 (and optionally list waves), then STOP and review the shown
# projects, items, blockers, version, digest, approval_warning, and status_notice:
"$ARTELCTL" waves show --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN" \
  --wave "$WAVE_ID" --format text
"$ARTELCTL" waves list --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN"
```

**Inspect current version independently of history size and page long wave history:**

`waves show` (`GET /v1/waves/{id}`) always returns the authoritative `current_version` directly by primary key regardless of how many versions exist and budgets history page packing against the full serialized response size (including `wave`, `current_version`, DB-enriched project descriptions, canonical paths, and JSON escaping, with a 2 MiB multi-entry packing budget, a separate 64 KiB reserve for tiny audit events, and guaranteed minimum forward progress of at least one entry per requested non-zero slice). `artelctl waves` uses a dedicated bounded 24 MiB CLI response limit to accommodate maximum-size DB-enriched wave specifications (up to 32 existing projects with 16 KiB descriptions and up to 4096-byte paths, 64 items with repeated `repo_common_dir`, and an `approved` decision with authorized attachments after JSON HTML escaping) across `preview`, `create`, `revise`, `show`, `decide`, and `list`, while all other CLI commands keep their existing 4 MiB response limit. Historical entries in `versions[]` are never treated as current or suggested for `decide`:

```sh
# Read only the authoritative current_version without loading historical pages:
"$ARTELCTL" waves show --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN" \
  --wave "$WAVE_ID" --versions-limit 0 --decisions-limit 0 --events-limit 0 --format text

# Page through versions, decisions, or events while has_more_* is true:
"$ARTELCTL" waves show --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN" \
  --wave "$WAVE_ID" --versions-after 0 --versions-limit 5 --decisions-limit 0 --events-limit 0
# Repeat with --versions-after <next_versions_after> until has_more_versions is false
# (same pattern with --decisions-after/--decisions-limit and --events-after/--events-limit).
```

**2. Record the owner's explicit decision on the reviewed v1 (separate step after human review):**

Only after reviewing the persisted v1 composition, `WAVE_DIGEST`, `approval_warning`, and `status_notice`, choose an explicit decision (`approved`, `rejected`, or `cancelled`) and submit it with a fresh `DECIDE_UUID`:

```sh
# Replace CHOOSE_DECISION with approved, rejected, or cancelled after reviewing v1:
DECISION=CHOOSE_DECISION
DECIDE_UUID=$(uuidgen | tr '[:upper:]' '[:lower:]')
"$ARTELCTL" waves decide --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN" \
  --wave "$WAVE_ID" --expected-version 1 --expected-digest "$WAVE_DIGEST" \
  --decision "$DECISION" --comment "Owner decision on reviewed v1" --request-id "$DECIDE_UUID"
```

**Alternative before deciding — revise v1 into v2 and review the new digest:**

If you need to adjust the specification before approving v1 (or to supersede v1 with a new immutable version), write an updated specification file (`WAVE_SPEC_V2="$ARTEL_TMP/wave-v2.json"`), append v2 with its own `REVISE_UUID`, inspect v2 and its own `WAVE_V2_DIGEST`, and then record a fresh human decision on version `2`:

```sh
WAVE_SPEC_V2="$ARTEL_TMP/wave-v2.json"
jq '.items[0].goal = "Prepare release checklist and verify rollback notes"' "$WAVE_SPEC" > "$WAVE_SPEC_V2"

REVISE_UUID=$(uuidgen | tr '[:upper:]' '[:lower:]')
V2_JSON=$("$ARTELCTL" waves revise --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN" \
  --wave "$WAVE_ID" --expected-version 1 --file "$WAVE_SPEC_V2" --request-id "$REVISE_UUID")
WAVE_V2_DIGEST=$(printf '%s\n' "$V2_JSON" | jq -r .digest)

# Review persisted v2 and its diff/conditions before deciding:
"$ARTELCTL" waves show --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN" \
  --wave "$WAVE_ID" --format text
```

After reviewing v2, record the owner's explicit decision against `--expected-version 2 --expected-digest "$WAVE_V2_DIGEST"` using a fresh `DECIDE_V2_UUID` (revising to v2 makes v1 stale, so deciding v1 is rejected with HTTP `409`):

```sh
DECISION_V2=CHOOSE_DECISION
DECIDE_V2_UUID=$(uuidgen | tr '[:upper:]' '[:lower:]')
"$ARTELCTL" waves decide --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN" \
  --wave "$WAVE_ID" --expected-version 2 --expected-digest "$WAVE_V2_DIGEST" \
  --decision "$DECISION_V2" --comment "Owner decision on reviewed v2" --request-id "$DECIDE_V2_UUID"
```

Boundaries and invariants:
- **Mandatory persisted version and digest pinning:** `waves preview` is read-only (version `0`, not persisted); `waves decide` requires both `--expected-version` and the exact 64-character lowercase hex `--expected-digest` of a persisted wave version shown by `create`, `revise`, or `show` (never auto-fetched). Missing, empty, or malformed digests fail locally with exit `2`; mismatched digests or stale versions fail on the daemon (`HTTP 409`) without recording a decision.
- **Freshness and receipt verification:** Fresh `approved` decisions re-verify live local conditions (Git `HEAD`, profile versions/fingerprints, boundaries, permissions, and shared-repository limits) without running agents, rejecting drift with `HTTP 409`. The CLI verifies that the returned decision receipt matches `--wave`, `--expected-version`, `--expected-digest`, and `--decision`.
- **Safe idempotent replay:** After a lost response or HTTP `5xx` on `waves create` (where no wave UUID was returned), inspect `artelctl waves list` and repeat `waves create` with the exact original `--request-id "$CREATE_UUID"` and identical `--file "$WAVE_SPEC"`. After a lost response or HTTP `5xx` on `waves revise` or `waves decide`, inspect `artelctl waves show --wave "$WAVE_ID"` and repeat the command with the exact original `--request-id` and identical arguments. Reusing `--request-id` with modified payload is rejected (`HTTP 409`).
- **Exit codes:** `0` on success, `1` on API, network, credential, authorization, or invalid-receipt error, and `2` on invalid CLI arguments or options.

#### Pi as a coordinator or developer

Either role accepts the same profile shape. The scheduler, assignment credentials, request channel, recovery and model negotiation apply to every adapter. To use Pi, replace the chosen role in the config with a profile like this, substituting the absolute installation paths, private HOME and model ID from that Pi installation.

```json
{
  "command": ["/opt/artel/pi/node_modules/.bin/openma-pi-acp", "--pi-package-dir", "/opt/artel/pi/node_modules/@earendil-works/pi-coding-agent", "--no-delegation"],
  "home": "/srv/artel/pi-home",
  "model": "provider/model-id"
}
```

Install the tested pair in an adapter directory with `npm install --prefix /opt/artel/pi --ignore-scripts @openma/pi-acp@0.1.9 @earendil-works/pi-coding-agent@1.5.2`, choosing a writable path. Configure the provider under the dedicated HOME. Pi advertises model values as `provider/model-id` and uses `thinking` for the optional reasoning level on supported models. This ACP path works without the observer extension or an interactive Pi session. [Pi ACP adapter](https://github.com/openma-ai/pi-acp).

#### Claude Code (`claude-agent-acp`) as a coordinator or developer

Claude Code uses the exact same core ACP scheduler, worktree isolation, claim-scoped assignment credentials, request channel, recovery, `revmux`/coordinator review, and metrics path as Codex, agy, and Pi—there is no separate Claude execution path, hardcoded model, or automatic package installation.

**Prerequisites:**
- Install the ACP adapter [`claude-agent-acp`](https://github.com/agentclientprotocol/claude-agent-acp) (`@agentclientprotocol/claude-agent-acp`) separately into a trusted directory outside the repository and daemon data directory (for example, `npm install --prefix /opt/artel/claude-acp --ignore-scripts @agentclientprotocol/claude-agent-acp`). **A plain `claude` CLI executable alone does not prove ACP support**; pointing a profile at a non-ACP `claude` binary fails closed before `session/prompt` (`invalid or interrupted ACP exchange`) without leaking stdout/stderr, and a bare `agentInfo.name: "claude"` is not classified as `adapter: "claude"`.
- Ensure Node (and any runtime executable required by your adapter installation) is available on `arteld`'s stripped worker `PATH` (`dirname(artelctl):/usr/local/bin:/usr/bin:/bin`), or invoke it explicitly via `/usr/bin/env PATH=... /path/to/claude-agent-acp` or `["/abs/path/to/node", "/abs/path/to/claude-agent-acp/dist/index.js"]`.
- Prepare a dedicated private profile `HOME` directory (mode `0700`, outside the checkout and daemon data dir) and set its canonical absolute path as the profile's `"home"` field (for example `/srv/artel/claude-home`). Sign in with `HOME` set to that profile `home` directory (leaving your personal `~/.claude` untouched), and configure noninteractive permissions under `<profile-home>/.claude/settings.json` (and/or via the optional ACP `options` entry below) for local Git, worktree edits, reading the assignment file, and calling `artelctl` on loopback, because Artel's ACP client always cancels interactive `session/request_permission` prompts.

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

For projects attached through a named ACP binding, select a review profile at attachment time if you plan to enable mandatory review later. Switching to `revmux` without a reviewer in that binding returns HTTP 409 and leaves the entire edit unapplied. An unbound project can still change its review mode before configuration.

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

- `timeout_seconds` defaults to `900` (max `3600`), `max_rounds` defaults to `3` (max `5`), `initial_profile` defaults to `"hybrid"`, `confirm_profile` defaults to `"hybrid-final"`, and `agy_bin` may optionally name an absolute `agy` executable. If omitted, Artel explicitly selects `agy` on its review PATH, overriding the revmux configuration file. Before running reviewers, Artel reads the selected roster and stages from `revmux config` and checks their executable paths against protected directories.
- Requirement latching and visibility: `review_required` in `WorkRequest` responses reflects the effective policy (`true` if latched or `project.review_mode == "revmux"`) while open, and the latched value once closed. Starting a request latches `review_required=1` when `review_mode == "revmux"`; downgrading the project or omitting `--acp-config` later never waives the check on `close`.
- Fail-closed worker boundaries: if a project with mandatory review lacks `projects.<id>.review` in `--acp-config`, `request-review` returns HTTP 409 (`conflict`), startup reconciles any saved `pending` review rounds to `error` with an owner notice, and `close` stays blocked (`409`).
- Outcome rules: only a valid JSON report with `gate_passed: true`, `gating_count: 0`, complete `sources` (`reported == expected`), and empty `sources.degraded` passes (exit code `1` with minor-only findings is valid). A `degraded` round blocks `close`, notifies the owner, and wakes the coordinator, who may request one explicit retry with `--retry-of REVIEW_ID` within `max_rounds`. After `error` or `interrupted`, inspect the last round and send the coordinator an owner message before an explicit retry. The retry uses a fresh revmux task because the previous task may already have archived a passing report.
- The total round budget applies across all tasks for a request. An owner message cannot reset it. At exhaustion, another round requires increasing the configured limit and restarting the daemon, then waking the coordinator. At five rounds, stop and inspect the result manually. A failed gate still prevents closure.
- Manual Pi observation and `artelctl results submit` / `reviews attach` remain a separate owner workflow outside autonomous `revmux` reviews.

### Submit, follow and recover a request

Follow the `$REQUEST` created by the readiness-gated step above from **Shell 2** without creating a second request (for any later request, gate `requests create` on `projects readiness` the same way):

```sh
# Shell 2 (uses PROJECT and REQUEST from the readiness-gated step above)
requests() { "$ARTELCTL" requests "$@" --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN"; }
requests list --project "$PROJECT"
requests show --request "$REQUEST"
requests cards --request "$REQUEST"
requests channel --request "$REQUEST"
requests decisions --request "$REQUEST"
requests reviews --request "$REQUEST"
requests result --request "$REQUEST"
requests result --request "$REQUEST" --format text
```

The submitter can disconnect after `create`. The project list shows upstream request states, `review_required`, and any prepared `workspace` binding (`{base_revision, branch, path, state}`, or `null` before preparation). Cards show the downstream stage, assigned developer, dependencies and revision. Reviews (`requests reviews`, `requests review --review REVIEW_ID`) expose the coordinator's and owner's chronological `revmux` rounds, checked `base_revision..head_revision` ranges, card versions, findings, and stop reasons.

On direct `start` (even when no ACP workers are configured) or before the first ACP turn, Artel pins `base_revision` once from the registered repository `HEAD` and prepares a local branch `artel/request/<request-id>` and linked Git worktree under the private `0700` sibling directory `<canonical-data-dir>.worktrees/<request-id>` outside daemon data, registered checkout, profile homes and credentials. Manual workspace operations (`start`, `move`, `close`, `request-review`) have a 90-second server budget. Checkout itself can take up to 60 seconds. Once accepted, `start` continues if the client disconnects. While the request is still in `todo`, a retry can reuse a prepared binding. Subsequent turns keep that base. After a successful `start`, repeating the same operation with the original idempotency key replays the saved response verbatim. A new key returns HTTP 409. Receipts from before schema v12 may omit `workspace`, and receipts from before schema v13 may omit `review_mode` or `review_required`. Coordinator and developer turns run inside that request worktree so the owner's registered checkout, branch and uncommitted edits stay untouched.

`workspace.state` (`binding` or `ready`) reports the **stored SQLite binding state**, not live filesystem availability: active ACP turns and revision-checked mutations (`move` to review/later stages, `request-review`, and `close`) verify the live worktree checkout and Git identity separately. For an ordinary simple request, `add-card` creates a ready `planned` card and wakes its developer immediately with no extra consultation turn. For a complex or risky request, the coordinator may selectively hold a `planned` card with `add-card --title TITLE --consultation` (`consultation: "pending"`, which does not wake development yet) and send an addressed consultation message (`message --recipient CARD_ID`) containing the goal, constraints, initial assumption, and risk question; while `consultation == "pending"`, the core rejects `move` to `development` (`HTTP 409`) so the developer inspects the local repository and replies once via `message --recipient coordinator` without starting implementation or triggering a false block, and only the coordinator may explicitly revise and release the card via `approve-card --card CARD_ID --expected-version VERSION --reason TEXT [--title UPDATED_TITLE] [--depends-on UUID ... | --clear-depends-on]` once the request channel records an ordered exchange (`coordinator -> CARD_ID` followed by `CARD_ID -> coordinator`, without parsing message text) and the developer's consultation turn is no longer active (`HTTP 409` on premature approval without changing version, transitions, or wake; `consultation: "resolved"`, recording a `planned -> planned` transition—preserving any replaced `depends_on` list for interval-accurate dependency-wait metrics—and waking the developer once dependencies are done; developer and owner calls return `HTTP 403`). Only a card's developer can move an approved `planned -> development` and `development -> review` with `revision` matching the verified worktree `HEAD` and bound branch tip strictly after `base_revision`; only the coordinator (with `--reason`) can accept or advance submitted cards (`(base_revision, tip]`, without substituting `revision`) or return a card from `review`, intermediate stages, or `done` back to `development` (omitting `revision`, clearing the stored revision, preserving history, and waking the developer). Once all cards are `done`, the coordinator verifies the original scenario on the final or integrated revision; when `review_required` is true, the coordinator invokes `requests request-review --revision REV --verification SUMMARY [--card-version ID@VERSION ...] [--retry-of UUID]` and releases the project slot so the daemon runs `revmux` under `<canonical-data-dir>.reviews`. `close` rejects unreviewed or stale targets (even with `--reason` on prior moves) unless the latest review round is `passed` for the exact `request_id`, `base_revision`, `head_revision`, and card versions. A configurable project concurrency limit (`max_concurrent_requests` in `--acp-config`, default `1`, max `8`, rejecting explicit `null`, `0`, and out-of-range values) rotates fairly among requests with ready ACP or `revmux` work in one unified queue order, while strictly enforcing at most one active executor per request/worktree (keeping a no-longer-ready setup claim held until adapter cleanup finishes); scheduling and `profile_key` stay keyed to the registered root rather than the worktree path. Posting a question wakes its recipient; once the asking turn finishes waiting for an owner decision (or when setup enters `setup_retry_backoff`), the slot is released without blocking other ready requests. Projects sharing a canonical pinned checkout path enforce the strictest active limit across that root regardless of claim order (never summing limits and still counting active archived work while keeping independent roots unstarved), whereas distinct checkout paths and projects run concurrently. The channel records explicit addressed messages. Use `--after NEXT_AFTER` for subsequent pages when a list reports a nonzero `next_after`.

An owner decision identifies the question, scope, options and recommendation. Set `DECISION` to its ID and `CHOICE` to an exact proposed option. The recorded answer wakes its author in that request. To inspect a review return or an external `revmux` round, set `CARD` or `REVIEW` to its UUID and inspect transitions or review details. When closing a request, the coordinator must provide a non-empty owner `--summary` (valid UTF-8, up to 8192 UTF-8 bytes, without duplicating the structured SHA, path, or local-delivery status; `request-review` does not take `--summary`), which is stored atomically alongside the coordinator's verification, exact Git revision and card versions. `show` and `result` retain `workspace` alongside `result`, leaving the local branch and worktree available for inspection (`git diff "$BASE..$REV"`, `git log "$BASE..$REV"`) without modifying the main checkout. `requests result` outputs structured JSON by default (`--format json`, preserving `summary`, `verification`, `cards`, `revision`, and `workspace` for agents and scripts); pass `--format text` for a human-readable summary showing the stored `summary`, full verified SHA, branch and worktree path when present, and an explicit note that delivery is local and unpublished. Text mode sanitizes ANSI/control sequences only at display time while preserving UTF-8 and line breaks, omits card lists and raw `verification` when `summary` is present (falling back to `verification` with an explicit note on legacy results without `summary`, or reporting that no result is recorded yet without assuming request state), and can be re-read after a daemon restart without invoking any model.

Autonomous role instructions in `internal/app/acp.go` are shared identically across Codex, agy, Pi, and Claude Code (manual Pi observation/delivery stays separate). Developers are no longer instructed to take a mandatory clarification turn before implementing clear work—they may move `planned -> development -> review` in a single turn while keeping real addressed clarifications available via `requests message --recipient coordinator`, and when a card has `consultation: "pending"` they inspect the codebase and return a grounded planning proposal without modifying files or moving the card. Assignment credentials remain strictly scoped to the single request: `artelctl requests decisions` returns only the current request's decisions and gives agents **no automatic access** to decisions, channels, or history of other requests (even within the same project). To carry a still-valid prior owner decision into a new request, state the confirmed choice and its scope explicitly in the new request's `--goal` or maintain it in active project documentation inside the repository. The core (`arteld`/SQLite/HTTP) enforces request-scoped authorization, direct developer submission without a required message, durable card consultation gating (`add-card --consultation`, `HTTP 409` on `move` while `consultation: "pending"`, coordinator-only `approve-card` requiring a recorded ordered `coordinator -> card -> coordinator` channel exchange and no active/unfinished consultation turn before approval, version CAS, cycle-checked `--depends-on`, `planned -> planned` audit transition, and restart-safe wake/handoff), dependency checks (`--depends-on`), non-blocking owner decision waits and blocking `close` while an open owner decision remains unanswered (never treating silence as consent), mandatory close `--summary`, the boolean `ready` field in HTTP `GET /v1/projects/{id}/readiness` (mapped by `artelctl projects readiness` to CLI exit codes `3` for `ready=false` and `0` for `ready=true`), and unchanged `revmux`/delivery/role boundaries; deciding when to consult a developer vs create a direct card, formulating the consultation prompt, staying read-only in the worktree during consultation, choosing decomposition, reversible technical details, semantic/scope applicability of prior confirmed decisions, recording rationale on a ready card without ending a turn on an informational message to `owner`, and when a real clarification or owner `ask` is warranted is model guidance rather than a server-enforced constraint (unit tests verify only that each role's guidance block is wired into `assignmentPrompt`, not live model adherence).

```sh
requests answer --request "$REQUEST" --decision "$DECISION" --choice "$CHOICE"
requests transitions --request "$REQUEST" --card "$CARD"
requests review --request "$REQUEST" --review "$REVIEW"
requests result --request "$REQUEST"
requests result --request "$REQUEST" --format text
```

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

### Owner approval and dependent requests (Epic 16, stage 2A)

Use the isolated owner shell and registered project above. The brief records intent at version zero. Preparing a proposal and approving it are separate owner actions. Neither the brief nor an unapproved first proposal creates implementation requests.

```sh
epic_goal() {
  "$ARTELCTL" epic-goals "$@" --project "$PROJECT" \
    --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN"
}
GOAL=$(epic_goal create --brief "Revoke access in open sessions" --epic-key live-roles | jq -er .id)
cat > "$ARTEL_TMP/proposal.json" <<'JSON'
{
  "expected_version": 0,
  "goal": "An existing session loses access on its next request after a role change",
  "boundaries": ["Local Git revision only", "Preserve the session API"],
  "criteria": [
    {"id":"role","description":"Persist revocation","required":true,"check":"Read back the changed role"},
    {"id":"access","description":"Deny the next operation","required":true,"check":"Reuse the open session and expect HTTP 403"}
  ],
  "delivery_scope": [
    {"key":"roles","title":"Update role storage","criteria_ids":["role"]},
    {"key":"cache","title":"Invalidate cached rights","criteria_ids":["access"],"depends_on":["roles"]}
  ]
}
JSON
epic_goal propose --goal "$GOAL" --file "$ARTEL_TMP/proposal.json"
epic_goal show --goal "$GOAL" | jq '{goal,versions,decisions,requests,plans}'
APPROVAL_KEY=$(uuidgen | tr '[:upper:]' '[:lower:]')
epic_goal decide --goal "$GOAL" --expected-version 1 --decision approved --request-id "$APPROVAL_KEY"
```

Retry the last command with the same key and inputs after a lost response, including after restarting the daemon. The receipt contains both request IDs. Only `roles` is eligible initially. Its current accepted result releases `cache`. Optional `epic_key` selects a discussion channel independently of these links.

For a different decision, replace the approval command with one of the following. Each version takes one decision. To revisit it, propose a new version with the previous `current_version` as `expected_version`. Inspect the new version and its `diff` before deciding again.

```sh
epic_goal decide --goal "$GOAL" --expected-version 1 --decision changes_requested --comment "Cover existing sessions on replicas"
epic_goal decide --goal "$GOAL" --expected-version 1 --decision deferred
epic_goal decide --goal "$GOAL" --expected-version 1 --decision rejected
```

The owner HTTP resource is `/acp/v1/projects/{project}/epic-goals`. Use the owner bearer credential and a fresh UUID in `Idempotency-Key` for each distinct POST. POST a brief such as `{"brief":"Revoke access in open sessions"}` to the collection. POST the file above to `/{goal}/proposals`, GET `/{goal}` for history and POST `{"expected_version":1,"decision":"approved"}` to `/{goal}/decisions`. Assignment credentials cannot read or mutate these resources. Both roles can read their own effective `epic_work` through `requests show`.

The history response always includes the current goal and request links. If it contains `next_after`, repeat `epic_goal show --goal "$GOAL" --after "$CURSOR"` with that exact value until the field is absent. The HTTP equivalent uses `?after=` with the URL-encoded cursor. Each decision travels with its proposal. Plan references advance independently in the same cursor. The history page and the `requests list` page each fit within 4 MiB. A short request list may still have more rows. Continue with its numeric `next_after` until zero.

Text limits apply to decoded UTF-8 bytes. The brief and goal each allow 16384 bytes, item titles 1024, and each boundary, criterion description, check, summary or comment 4096. OpenAPI exposes these limits as `x-max-utf8-bytes`.

Every criterion needs a check. Each required criterion also needs at least one responsible item. Dependency keys must form an acyclic graph. Reordering lists retains approval. Changing shared boundaries or the overall goal suspends all items. Other condition changes suspend the affected items and their dependents. Suspended work has `epic_work.version` zero. A link exposes its effective `goal_version` when approved and its historical `result_version` when closed. A mismatched closed result stays in history and cannot release dependents or pass delivery checks. This stage does not automatically reopen closed requests. Saving a card plan freezes its request ID, plan version and effective conditions version without deciding the goal.

For manual coordinator and developer actions with a static credential, read `requests show` **before** working. If `epic_work` is present, keep its positive `version` with that work. Pass it as `--expected-epic-version` (HTTP body field `expected_epic_version`) on `start`, `add-card`, `approve-card`, `move`, `save-plan`, `ask`, `message`, `request-review` and `close`. An active ACP claim already pins the version. Owner messages and answers remain available. Omit the field for ordinary requests and explicit legacy links.

For example, a coordinator who prepared a plan against item version 1 and a developer who verified a revision under the same conditions can use their respective static credentials as follows.

```sh
"$ARTELCTL" requests save-plan --agent-file "$COORD_GRANT" --endpoint "$ARTEL_ENDPOINT" \
  --expected-epic-version 1 --expected-version 0 --card "$CARD" --text "Check revocation in open sessions"
"$ARTELCTL" requests move --agent-file "$DEV_GRANT" --endpoint "$ARTEL_ENDPOINT" \
  --expected-epic-version 1 --card "$CARD" --expected-version 2 --state review --revision "$REV"
```

The item version can remain unchanged across revisions to other items. The card or plan counter still goes in `--expected-version`. Retry an unknown outcome with the original payload and key. Missing or stale item versions cause HTTP 409 before receipt lookup. If conditions change, inspect the saved plan or card and reassess the work before submitting a fresh mutation. Never refresh the number automatically on a prepared payload.

#### Isolated coordinator research (Epic 16, stages 2B and 2C)

Both paths share the same managed epic goal, immutable version history, owner decisions, and dependent-request materialization:

- **Manual path (`create → propose → decide`)** works with or without ACP and without host research isolation.
- **Isolated research path (`create → research → show → decide`)** lets the owner explicitly ask a configured research adapter to inspect a pinned Git commit read-only and submit a verified proposal version. Approval is still required before creating implementation requests or worktree branches.

Recording an idea (`create`), submitting a manual proposal (`propose`), and recording a decision (`decide`) **never** auto-start research.

##### Configure research in the private project profile

Native is the default research mode. To enable it, add a `research` object to the existing project entry in the private `--acp-config` file. Keep the existing coordinator and developer profiles for ordinary work. The native adapter requires its own canonical private HOME, outside the project, daemon state, and all other profile homes. Its executable must resolve outside the project, managed worktrees, and private Artel roots.

This example uses Codex ACP and the named option confirmed in an owner-controlled profile. Substitute your installed adapter, model, and absolute paths. Other ACP adapters can use their own named option and policy file.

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

Set the research HOME and its `.codex` directory to mode `0700` and the policy file to `0600`. Keep that file limited to non-secret settings. For this example the Codex policy in `.codex/config.toml` is:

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

Use the main checkout's absolute path in the `projects` entry so the repository's `.codex/config.toml` cannot change the approved behavior in research worktrees. Set up sign-in through the adapter using the dedicated research HOME. Artel reads the selected policy file for the queue binding and requires that file to have one filesystem link. The adapter manages sign-in and provider access itself. Native relies on the adapter to apply its command sandbox and report any mode change. `projects readiness` checks the ordinary roles. When research is enqueued, Artel checks the native HOME, the full launch command and its resolved dependencies in the research fixed `PATH` (`/usr/local/bin:/usr/bin:/bin`, omitting `dirname(artelctl)` and rejecting `GIT_*` overrides in `env`/`env -S`), and the policy file without launching the adapter. ACP confirmation records the model, level if configured, and policy that the adapter reports. Verify actual command restrictions with the installed adapter before trusting it with a real project.

To select the host-enforced Landlock path, set the project's research object to `{"mode":"landlock"}`. It uses the configured coordinator's command with an ephemeral HOME and requires both Linux process supervision and Landlock ABI 9 or later with seccomp-BPF. Native requires Linux process supervision and works without Landlock, relying on the trusted adapter for command sandboxing. In Landlock mode, every resolved dependency of the coordinator's launch command must also stay covered by the existing Landlock allow-list without expanding allowed paths or switching modes; native mode verifies command dependencies without requiring Landlock coverage. Both modes enable Linux process supervision (subreaping) and run the same capability and launch checks at HTTP enqueue (after exact replay), before worktree preparation, before adapter launch (`BeforeLaunch` and `prepareResearchIsolation`), and again in `BeforePrompt`: drift or capability loss detected before startup prevents adapter launch (`research_policy_changed` when cleanup succeeds, or `isolation_unavailable`; cleanup failures keep priority), whereas drift detected in `BeforePrompt` occurs after the adapter has started for ACP negotiation and stops the turn before sending `session/prompt`. Passing preflight does not guarantee launch will succeed because the supervisor still enforces subreaping at actual start in both modes, while Landlock and seccomp-BPF are applied only in `landlock` mode (in `native` mode, command sandboxing is provided by the trusted adapter). A failure in either mode leaves the selected mode in effect.

Restart the temporary daemon with the edited `--acp-config "$ACP_CONFIG"` before enqueueing. To stop new research, wait for the current attempt to settle, remove the research object and restart. Stopping the daemon during a running attempt may leave an `unknown` outcome. To return to Landlock use its explicit setting and restart. Queued attempts whose policy changed fail before model use, and switching modes requires a new explicit attempt. Manual `propose` remains available throughout.

Create a **fresh** goal (`$RESEARCH_GOAL`) rather than reusing an already-approved manual goal. After each `research` command, poll `epic_goal show --goal "$RESEARCH_GOAL"` until `research.state` reaches `"proposed"`. If `research.state` ends in `"failed"`, `"superseded"`, or `"unknown"`, stop and inspect `research.reason_code` before taking any further action.

```sh
# Using the epic_goal helper on the temporary project ($ARTEL_TMP / $PROJECT):
RESEARCH_GOAL=$(epic_goal create \
  --brief "Revoke access in open sessions" \
  --epic-key live-roles-research | jq -er .id)

RESEARCH_1=$(uuidgen | tr '[:upper:]' '[:lower:]')
epic_goal research --goal "$RESEARCH_GOAL" --expected-version 0 --request-id "$RESEARCH_1"

# Poll show until research.state is "proposed". Stop if it is failed, superseded, or unknown.
epic_goal show --goal "$RESEARCH_GOAL" | jq '{goal,research,versions,decisions}'

# Only after version 1 is proposed (created_by="coordinator", research_base_sha, research_turn_id),
# request changes and explicitly enqueue a follow-up research attempt:
RETURN_1=$(uuidgen | tr '[:upper:]' '[:lower:]')
epic_goal decide --goal "$RESEARCH_GOAL" --expected-version 1 --decision changes_requested \
  --comment "Also verify already-open sessions" --request-id "$RETURN_1"

RESEARCH_2=$(uuidgen | tr '[:upper:]' '[:lower:]')
epic_goal research --goal "$RESEARCH_GOAL" --expected-version 1 --request-id "$RESEARCH_2"

# Poll show again until research.state is "proposed". Stop on any non-proposed terminal state.
epic_goal show --goal "$RESEARCH_GOAL" | jq '{goal,research,versions,decisions}'

# Approve only after version 2 is proposed and you have reviewed its diff:
APPROVE_2=$(uuidgen | tr '[:upper:]' '[:lower:]')
epic_goal decide --goal "$RESEARCH_GOAL" --expected-version 2 --decision approved --request-id "$APPROVE_2"
```

**CLI and HTTP contract (`POST /acp/v1/projects/{project}/epic-goals/{goal}/research`):**
- Owner-only (`--token-file`, `Idempotency-Key` UUID, body `{"expected_version": N}`). Unknown body fields (such as `base_sha`, `state`, or `command`) are rejected (`HTTP 400`).
- `--expected-version` is mandatory and non-negative: omitting `--expected-version` exits `2`, distinct from explicit `--expected-version 0` (used for a recorded goal without a proposal yet, including pre-upgrade 2A goals that have a non-empty `brief`). Goals without a `brief` cannot start research.
- For `current_version > 0`, research is permitted only after a `changes_requested` decision on that exact version. `approved`, `deferred`, `rejected`, undecided versions, stale versions, archived projects, and goals with an active attempt return `HTTP 409`.
- Owner authorization runs before any receipt lookup. An exact idempotent replay (same `Idempotency-Key`, project, goal, and `expected_version`) returns the original committed enqueue receipt (with the originally pinned `base_sha`) **before** checking Git `HEAD`, coordinator configuration, or host supervision/isolation—even if `HEAD` moved, ACP was turned off, host supervision became unavailable, or the daemon restarted. On transport failure, HTTP `5xx`, or stdout write failure, `artelctl` prints the retry `--request-id <UUID>` to stderr and exits `1`.
- `epic_goal show` returns the optional `research` field (`attempt_id`, `goal_id`, `project_id`, `state`, `expected_version`, `decision_id`, `base_sha`, `reason_code`, `produced_version`, and timestamps) alongside `versions`, `decisions`, `requests`, and `plans` within the existing 4 MiB page budget and `--after` cursor. Raw adapter output, secrets, and absolute host paths are never returned.

**Policy binding and shared background operations queue**

- Schema v31 adds the chosen mode and profile fingerprint to `epic_research_attempts`. The fingerprint covers the declared profile, canonical executable, ordered canonical launch dependencies (roles, access modes, and symlink-resolved targets in the research `PATH`), and, for native, the sandbox option and contents of the designated policy file. Arguments, environment values, policy contents, and credentials stay out of SQLite. The queue re-resolves dependencies without caching and checks the binding before launching the adapter (`BeforeLaunch` and `prepareResearchIsolation`) and again in `BeforePrompt`: secondary symlink retargets detected before startup fail with `research_policy_changed` (when cleanup succeeds; cleanup failures keep priority) and zero adapter launches, whereas retargets detected in `BeforePrompt` occur after adapter startup and stop the turn before sending `session/prompt`. A v30 attempt without a fingerprint can proceed only under explicitly selected Landlock.
- Active `background_operations` (`setup` and `running`) count toward the same per-project (`max_concurrent_requests`) and shared-root concurrency limits alongside ACP turns and `revmux` rounds regardless of operation `kind`, sharing fair `queue_turn` rotation so neither ordinary requests nor research starve each other.
- Only explicitly registered handlers (currently `epic_research` via `app.BackgroundOperations` / `WithEpicResearch`) enable claiming of their kind (`ProjectWorkClaimOptions.IncludeResearch`, default `false`). Unknown or unregistered `queued` kinds are never claimed, never block neighboring work, and return `app.ErrUnsupportedBackgroundWork` if dispatched without a registered handler. Future background operation types plug in a handler and kind-specific table without rewriting shared slot accounting or crash recovery.

**Adapter execution and verification**

- Both modes use a detached worktree pinned to `base_sha`, an ephemeral private `TMPDIR`, `session/new` over ACP v1, a stripped environment and a supervisor that reaps descendants. The daemon starts the validated canonical executable and preserves its configured arguments, including `argv[0]`. Artel passes the designated permanent private HOME for native and a fresh ephemeral HOME for Landlock. Owner and assignment credentials stay with Artel. Post-turn Git verification rejects changed checkout state before a proposal is accepted.
- Native requires ACP confirmation of the configured options before prompt admission. The client processes updates during the durable gate and throughout the turn. An observed loss before admission suppresses the prompt, including after the `running` transaction. An observed loss during the turn stops execution and discards the output. Timely reporting and actual enforcement depend on the trusted adapter.
- The adapter must return a single UTF-8 JSON object containing exact fields `goal`, `boundaries`, `criteria`, `delivery_scope` (no duplicate, unknown, or case-aliased keys and no trailing JSON). The kernel binds project, goal, expected version, turn ID, and `base_sha` server-side and commits version `N+1`, internal result receipt (`epic-research-result:<attempt_id>`, separated from owner UUID idempotency keys), and attempt completion atomically via `Store.AcceptEpicResearch` (which requires a valid active `Claim`).
- **Filesystem/process restrictions:** Landlock allow-lists only the ephemeral detached worktree (read-only), the adapter executable (and any explicitly allowed read paths), minimal system runtime paths, ephemeral `HOME`/`TMPDIR` (read-write), and `/dev/null`; it blocks read/write to `DataDir`, `TokenFile`, grants, `ReviewsRoot`, profile `HOME`s, `RepoCommonDir`, `ProjectRoot`, sibling worktrees, `/tmp`, `/var/tmp`, external Unix sockets (`LANDLOCK_ACCESS_FS_RESOLVE_UNIX`, `LANDLOCK_SCOPE_ABSTRACT_UNIX_SOCKET`), and cross-domain signals (`LANDLOCK_SCOPE_SIGNAL`). Seccomp-BPF blocks `chmod`/`chown`/`utimes`/`xattr`/`ptrace`/`mount`/`unshare`/`io_uring_setup`, foreign/x32 ABI, and cross-process `prlimit64`. Repositories with external `filter.*.smudge`/`.clean`/`.process` Git filters are rejected before checkout.
- Live adapters may require network access to reach model APIs. Landlock mode leaves IP networking to host or adapter policy. In the native example, the adapter's permissions profile restricts networking by its sandboxed commands.

**Unavailable isolation or missing ACP (fail-closed, manual path preserved):**
- Missing trusted native configuration, unavailable policy files, unavailable Linux process supervision (in either mode), or unavailable Landlock/seccomp (in `landlock` mode) cause `HTTP 409` before enqueue without creating a new operation. If supervision or required isolation is lost later—before worktree preparation or right before `BeforePrompt`—the attempt finishes as `failed` (`isolation_unavailable`) with zero model prompts and no proposal, without switching modes. Failure to negotiate or preserve the native policy after enqueue terminates the attempt with a safe reason code. See `research_policy_changed`, `research_policy_unconfirmed`, `research_policy_lost`, or `research_session_refused`.
- Manual `artelctl epic-goals propose` and `decide` and exact idempotent replay of an earlier enqueue receipt remain fully functional without ACP or research supervision/isolation; ordinary ACP development does not depend on research capability checks.
- If `arteld` restarts without `--acp-config` or without the project's `coordinator` profile while an attempt is still `queued`, startup reconciliation finishes that queued attempt as `failed` (`acp_not_configured` or `coordinator_profile_not_configured`). Replaying the original `--request-id` still returns the original enqueue receipt; after restoring the profile, enqueue a new attempt explicitly with a new `--request-id`.

**Attempt states, failure recovery, and owner actions:**

| `research.state` | Meaning | Owner action |
| --- | --- | --- |
| `queued` | Enqueued and waiting for a free project/root slot | Safe to close CLI. Another key returns `409`. Survives restart while coordinator profile stays configured; reconciled to `failed` if ACP or profile is removed |
| `setup` | Slot held; `BeforePrompt` has not authorized `session/prompt` yet | Wait for transition. After a daemon crash and `CleanupLock` confirmation, `RecoverACP` marks it `failed` (`daemon_restart_before_prompt`), allowing an explicit retry with a new key |
| `running` | `BeforePrompt` verified the mode's supervision/isolation requirements, repository identity, claim, version, and decision and authorized sending `session/prompt` against pinned `base_sha`. This records authorization and possible prompt transmission, not proven delivery to the model | Wait for result. On crash recovery, if a proposal version with `research_turn_id = attempt_id` already committed, state resolves to `proposed`; otherwise `unknown` (`daemon_restart_outcome_unknown`) |
| `proposed` | Verified version `N+1` (`created_by: "coordinator"`), internal result receipt, and attempt completion (`background_operations.state = 'succeeded'`) committed atomically | Inspect `epic_goal show` (including `diff` and `research_base_sha`) and run `epic_goal decide` |
| `failed` | Terminal failure with safe `reason_code` (`isolation_unavailable`, `acp_not_configured`, `coordinator_profile_not_configured`, `project_archived`, `project_root_changed`, `daemon_restart_before_prompt`, `project_repository_changed`, `project_path_unsafe`, `project_repository_invalid`, `research_timeout`, `research_verification_failed`, `research_cleanup_failed`, `research_proposal_invalid`, `research_proposal_rejected`, `research_output_empty`, `research_output_invalid`, `research_output_too_large`, `research_execution_failed`); process reaped, no version saved, independent work continues. Archiving a project immediately fails queued attempts with `project_archived` so unarchiving does not restart stale work. If the project's registered root path changed while queued (`project_root_changed`), a fresh attempt uses the project's current registered root | Fix the underlying condition and explicitly enqueue a new attempt with a fresh `--request-id`, or submit manually via `epic_goal propose` |
| `superseded` | Goal version or decision changed before prompt or before acceptance (`goal_version_changed`, `goal_decision_changed`) | Work with the current version; an already accepted manual `propose` takes precedence and late model output never overwrites it |
| `unknown` | Run interrupted after `BeforePrompt` authorization without proof of delivery or outcome (`daemon_restart_outcome_unknown`) | Inspect `epic_goal show`; blind re-enqueue on the same version is blocked (`409`). Submit manually via `epic_goal propose` if needed |

No outcome triggers an automatic paid retry. If descendant reaping cannot be confirmed (`acp.ErrCleanupPending`), the slot is **not** released, `CleanupLock` protection is preserved, and unsafe scheduling halts until restart recovery confirms cleanup. See [Safe isolated research turn (2B and 2C)](architecture/epic-research.md) for OS isolation internals and [plan 2C](plans/completed/20261220-epic-research-queue.md) for the results of `pre-mr` and `revmux` in the local branch. Owner acceptance with a live adapter is pending.

### Epic decision channel between requests of one epic (Epic 15)

The owner may attach an optional, immutable, project-scoped `--epic-key` (`[a-z0-9][a-z0-9._-]{0,127}`, separate from `--delivery-goal-id`) when creating a request. Epic membership is never inferred from branch names, goals, titles, or timestamps, and cannot be rebound later.

Both ACP roles check `epic_key` in `requests show` with their current assignment credential. An absent or empty value means there is no shared channel. A managed request can still have effective conditions and dependencies in `epic_work`. A nonempty `epic_key` identifies only the shared channel for `(project_id, epic_key)`.

Follow any active [planning skill](#optional-role-planning-skill-for-pre-implementation-consultation) before using epic commands. If its `on_missing: "block"` rule applies, stop immediately before any epic command or mutation, including `epic-ack`, `epic-publish` and `message`. When consultation can proceed, a developer with `consultation: "pending"` uses the turn to inspect the repository and send one grounded reply via `message --recipient coordinator`, then ends the turn without epic operations.

```sh
# Owner binds two requests in the same project to the same epic_key:
"$ARTELCTL" requests create --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN" \
  --project "$PROJECT" --epic-key epic-15 --goal "Request A goal"
"$ARTELCTL" requests create --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN" \
  --project "$PROJECT" --epic-key epic-15 --goal "Request B goal"
```

#### Reading and acknowledging decisions

Start each unread pass from the saved read position by omitting `--after` and `--history`.

```sh
"$ARTELCTL" requests epic-channel --endpoint "$ARTEL_ENDPOINT" --agent-file "$AGENT_GRANT"
```

Process `items` in order. When a page reports a nonzero `next_after`, repeat the command with `--after "$NEXT_AFTER"`, using that page's value. Continue until `next_after` is `0`, which marks the end of the results visible when that page was read. Reading a page leaves the durable cursor untouched.

After a complete, nonempty pass, set `LAST_PROCESSED_SEQ` to the last `items[].seq` in the range you processed without gaps from the saved read position. Confirm it manually.

```sh
"$ARTELCTL" requests epic-ack --endpoint "$ARTEL_ENDPOINT" --agent-file "$AGENT_GRANT" \
  --through-seq "$LAST_PROCESSED_SEQ"
```

Leave the cursor at its saved position after an empty or interrupted pass. After an interruption, start unread again without `--after` so that unacknowledged items are visible again. For reference, add `--history` to `epic-channel` and use the same pagination. History reads independently of the saved cursor and leave it untouched.

For example, after you process a page ending at `seq=1`, a sibling request can publish `seq=2`. If your pass ended at `1`, acknowledging through `1` leaves `2` visible on the next unread pass. If you publish `seq=3` and acknowledge through `3` using the publication response or a number taken from history without processing `2`, the next unread pass skips the sibling's decision. The server verifies that the acknowledged sequence exists and advances the cursor through that sequence. Checking that you processed each message through that point is your responsibility.

#### Sharing decisions with sibling requests

Publication is voluntary. Publish when the information changes a decision or action for someone working on a sibling request. State whose work it affects and distinguish a proposal from an agreement. Skip progress reports, green test runs, duplicate status updates and text confirmations. Use `epic-ack` for manual read confirmation.

```sh
"$ARTELCTL" requests epic-publish --endpoint "$ARTEL_ENDPOINT" --agent-file "$AGENT_GRANT" \
  --text "Local verification order agreed. Request A records the migration revision first. Request B then verifies compatibility against that revision."
```

Use the current request channel for addressed messages and handoffs. Epic operations neither wake participants nor complete a handoff.

Boundaries and invariants:

- Scope `(project_id, epic_key)` and metadata (`source_request_id`, `author`, `author_role`, `created_at`) are derived exclusively on the server from the caller's authenticated active assignment; attempts to supply them in the JSON body are rejected (`HTTP 400`), and referencing a foreign `source_request_id` with another request's grant is rejected (`HTTP 401`).
- Only active `phase='running'` coordinator or developer card assignments of a request bound to `epic_key` may publish, read (`unread` or `history`), or acknowledge; owner tokens and unbound requests are rejected (`HTTP 403`), and static/expired/non-running claims are rejected (`HTTP 401`) before receipt replay.
- Different epics in the same project and identical `epic_key` values in different projects are isolated with separate per-scope monotonic `seq` counters (`1, 2, ...`).
- Retrying `epic-publish` or `epic-ack` with the same `--request-id` (`Idempotency-Key`) after a lost response—even under a new session and new active `claim`—replays the original receipt without duplicating messages or regressing cursors.
- `epic-ack` requires an existing `through_seq` in the caller's own epic channel and updates `(request_id, participant)` monotonically (`max(last_read_seq, through_seq)`).
- Publishing writes only to the epic channel and keeps request permissions intact.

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
- **Duration limit and outcomes:** `timeout_seconds` applies to the whole block and defaults to `30` (allowed range `1..60`, fitting inside the `90s` HTTP handler / `95s` write deadline / `100s` CLI budget). When the check exceeds its timeout, the supervisor terminates and reaps the process tree and `arteld` returns `HTTP 504` (`timeout`, unknown outcome—never recorded as passing). On client cancellation or disconnect, the supervisor likewise stops the process tree and never records a passing check, while an HTTP response is not guaranteed; if descendant termination/reaping exceeds the bounded supervisor wait (`ErrCleanupPending`) or the client disconnects early, descendant cleanup may continue in the background after the response. Normal exit `0` saves `checks_passed: true` for the exact `(base_revision, assembled_revision)` pair; normal nonzero exit saves `checks_passed: false` (`HTTP 200`) and prevents acceptance; launch errors, external signals, or config/integrity rejections fail without recording a passing check. To replay a committed receipt without re-running the command (including if `delivery_checks` is later removed), repeat `verify` with the original `--group`, `--unit`, `--expected-version`, and `--request-id` (reusing `--request-id` with changed inputs returns `HTTP 409`).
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

`GET /acp/v1/events` and `GET /acp/v1/stream` emit durable, privacy-safe lifecycle events (`decision_requested`, `decision_answered`, `work_blocked`, `request_completed`, `request_closed_external`, `card_done`) scoped by the daemon's `instance_id`. Payloads carry only typed identifiers and state metadata (never question prose, options, channel dialogue, secrets, or tool output); fetch details separately with owner credentials via `requests decisions`, `requests review`, `requests result`, `requests channel`, or `notifications details`.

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

- The command prints one JSON line for the next `decision_requested`, `work_blocked` or `request_completed` event. It advances the cursor past `card_done`, `decision_answered` and `request_closed_external` without printing them. Before acting, read the current decision, channel or result using owner credentials. The command cannot wake an inactive conversation.
- Exit 0 confirms output and cursor persistence. Exit 1 covers cancellation before a match (including SIGINT or SIGTERM), cursor errors and output failures. Invalid flags return 2. Without `--until`, the subscription streams continuously and a normal cancellation returns 0.
- If stdout succeeds but saving the cursor fails, the same event can appear again. Deduplicate by `(instance_id, event_id)`. Both modes hold a private advisory lock beside the cursor from before loading it until exit. A second watch on that path fails. Leave the lock file in place, even between invocations.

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

The owner-only `PUT /acp/v1/requests/{request}/close-external` validates the evidence and current block in one transaction. It rejects an archived project, a stale or unrelated event, missing or different evidence, ACP in setup or running, and pending or running review with HTTP 409. An event for a degraded round without a blocked participant is insufficient. Supply a nonempty reason up to 8192 UTF-8 bytes after trimming. Repeat an uncertain response with the same idempotency UUID and normalized payload to retrieve the original JSON receipt, including its server timestamp, even after project archival. A different payload after trimming the reason, or a fresh closure after success, returns HTTP 409.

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
with a real temporary daemon and pinned Pi; see
`docs/experiments/pi-bridge-delivery/product-slice-evidence.md` for scope and
recovery limits.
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
`./scripts/with-test-binaries python3 -B integrations/pi-observer/tests/questions_pty.py`. Both local final
gates passed on the previously recorded candidate; those results do not cover
review fixes, re-review, manual acceptance or a pilot. See
[owner-questions evidence](experiments/pi-bridge-delivery/owner-questions-evidence.md#task-6-повтор-после-двух-исправлений-в-тестах).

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
Implementation evidence lives in [observer experiments](experiments/pi-observer/README.md)
and its storage/http/extension/desktop/navigation/recovery records. Completed plans
are historical evidence, not active runtime instructions; this stable page remains
the entry point when ralphex archives a plan.

## Read-only multi-project TUI (`arteltui`)

`arteltui` is a standalone Go terminal overview binary with a Russian UI for watching all active projects served by one local `arteld` instance (Epic 9, steps 1 and 2a, plus read-only activity and live Kanban observation from stages 3A and 3B). It is strictly read-only. It reads bounded current-state snapshots via owner-only `GET /v1/overview` (using partial SQLite indexes without scanning closed request history, separating attention, live executors (`setup`/`running` ACP turns and `pending`/`running` `revmux` reviews), and other `in_progress` requests from an independent reserved `queued_requests` slice (`queue_limit`, `queued_truncated`) and compact independently paginated `open_questions` (`question_limit`, `question_after`, `questions_truncated`, `total_open_questions`), with `attention_truncated`/`active_truncated` continuation flags, `open_after` cursor pagination, and response-size backoff), owner-only board pages via `GET /v1/kanban/goals` and `GET /v1/kanban/tasks`, on-demand changed-path snapshots for one open active request via `GET /v1/kanban/requests/{id}/files`, on-demand detail `GET` endpoints (loading full options/scope/recommendation from the bounded `GET /acp/v1/requests/{id}/decisions` history of the request details, historical `RequestMetrics`, and—only when opening the «Время и ревью» report for one selected request—`GET /v1/stats/requests/{id}/reviews` plus the same bounded decisions read reduced to identifiers and timestamps, while updating live timers from compact overview ticks without overwriting de-overlapped ACP effort and caching settled completed details/reports; with boundary-aware preview secret redaction, source/participant/timestamp-matched blocker notices, unambiguous display quoting, and Bash-safe `--choice=...` literals), and live `/acp/v1/stream` SSE wakeups after a bounded tail catch-up (falling back to periodic polling when historical events exceed the catch-up window). It never opens SQLite directly, never mutates daemon state, and has no `agterm` or external terminal dependency. All owner write actions (answers, unblock messages, goal decisions, request creation) stay in `artelctl`.

### Build and run

Build with `make build`, which produces `build/bin/arteltui` alongside `arteld` and `artelctl`. Launch in any standard interactive terminal (TTY):

```sh
./build/bin/arteltui --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN"
```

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
- Main screen (`ViewMain`): `↑`/`↓` or `j`/`k` (move selection), `PgUp`/`PgDn` (page), `Home`/`g` and `End`/`G` (top/bottom), `Tab` (switch between attention block and feed), `Enter` or `Space` (open question, blocker, request details, or toggle completed header), `c` (expand/collapse completed requests), `b` (open Upstream goals Kanban), `t` (open Downstream all-tasks Kanban).
- Upstream goals Kanban (`ViewKanbanGoals`): `←`/`→` or `h`/`l` (switch columns), `↑`/`↓` or `j`/`k`/`PgUp`/`PgDn`/`Home`/`g`/`End`/`G` (move selection in active column), `Tab` (jump to next non-empty column), `Enter` (open Downstream filtered to selected goal), `a` or `t` (open Downstream for all tasks), `f` (cycle project filter), `[`/`p` and `]`/`n` (previous/next page), `Esc` or `Backspace` (return to overview).
- Downstream tasks Kanban (`ViewKanbanTasks`): `←`/`→` or `h`/`l` (switch columns), `↑`/`↓` or `j`/`k`/`PgUp`/`PgDn`/`Home`/`g`/`End`/`G` (move selection in active column), `Tab` (jump to next non-empty column), `Enter` (open `ViewRequest` for selected task), `a` (clear goal filter to show all tasks), `f` (cycle project filter), `[`/`p` and `]`/`n` (previous/next page), `Esc` or `Backspace` (return to previous view restoring selection, page, column, and scroll).
- Question / blocker detail (`ViewAttention`): `↑`/`↓` or `j`/`k`, `PgUp`/`PgDn`, `Home`/`g`, `End`/`G` (scroll), `Enter` or `d` (open linked request details), `Esc` or `Backspace` (return to previous view).
- Request detail (`ViewRequest`): `↑`/`↓` or `j`/`k`, `PgUp`/`PgDn`, `Home`/`g`, `End`/`G` (scroll), `t` or `Enter` (open «Время и ревью» report), `o` (open active question or blocker when available), `Esc` or `Backspace` (return to previous view).
- «Время и ревью» report (`ViewRequestReport`): `↑`/`↓` or `j`/`k`, `PgUp`/`PgDn`, `Home`/`g`, `End`/`G` (scroll), `p` (open «Приёмка и помощь» for card acceptance, final review, owner-credential records, recoveries, and `external_completion`), `a` (open «Сравнение агентов» for time and token shares), `c` or `Enter` (open «Сравнение карточек»), `Esc` or `Backspace` (return to request details preserving scroll).
- «Приёмка и помощь» (`ViewRequestAcceptance`): `↑`/`↓` or `j`/`k`, `PgUp`/`PgDn`, `Home`/`g`, `End`/`G` (scroll), `Esc` or `Backspace` (return to «Время и ревью» preserving scroll).
- «Сравнение агентов» (`ViewAgentCompare`): `↑`/`↓` or `j`/`k`, `PgUp`/`PgDn`, `Home`/`g`, `End`/`G` (scroll), `Esc` or `Backspace` (return to «Время и ревью» preserving scroll).
- «Сравнение карточек» (`ViewCardCompare`): `↑`/`↓` or `j`/`k` and `PgUp`/`PgDn` (scroll within a tall selected card or at list boundaries before moving selection by `card_id`), `Home`/`g` (first card / top), `End`/`G` (last card / bottom), `Enter` (open «История карточки» for the selected card, including single-card requests), `Esc` or `Backspace` (return to «Время и ревью»).
- «История карточки» (`ViewCardHistory`): `↑`/`↓` or `j`/`k`, `PgUp`/`PgDn`, `Home`/`g` (top), `End`/`G` (bottom of full history), `Esc` or `Backspace` (return to «Сравнение карточек» preserving selected `card_id` and scroll offset).
- Help (`ViewHelp`, opened with `?`): `↑`/`↓` or `j`/`k`, `PgUp`/`PgDn`, `Home`/`g`, `End`/`G` (scroll on narrow/short terminals), `Esc`/`Backspace`/`Enter`/`?`/`h` (close help preserving underlying view selection and scroll).
- Global: `r` (force refresh, invalidating settled completed detail/report/acceptance/agent-comparison/card-comparison/card-history caches and resetting automatic retry budgets), `?` (toggle in-app keybinding help), `q` or `Ctrl+C` (exit cleanly, restoring alternate screen, cursor visibility, and full TTY `termios` without affecting the daemon queue or running agents).

### Live Kanban boards and active workspace files (read-only)

Stages 3A and 3B add strictly read-only Kanban observation and on-demand workspace path snapshots in `arteltui` without adding write commands, board approval, shared-file overlap matching, epic assembly, or WebUI.

- **Upstream goals (`GET /v1/kanban/goals`)** returns one bounded page across active non-archived projects (`project_id`, `limit` 1..200 with default 50, `after` cursor, 4 MiB response cap). `arteltui` groups goals into `Идеи`, `Исследование`, `Согласование`, `В работе`, and `Завершено / Архив`. Completed work (`works_completed`) displays `Работы завершены · общая проверка не подтверждена` and omits any acceptance mark.
- **Downstream tasks (`GET /v1/kanban/tasks`)** returns one bounded page of cards and cardless requests (`project_id`, `goal_id`, `limit` 1..200 with default 100, `after` cursor, 4 MiB cap). Columns map `planned` to `Ожидание`, `development` to `Разработка`, `review` to `Ревью`, `testing` to `Проверка`, `pull_request`/`release` to `Поставка` (with stage detail), `done`/`closed_external` (with explicit external-closure marker) to `Готово`, and unknown stages to a dedicated `Неизв. стадия` column. Cards prioritize title, role, confirmed 3A action and age from matching `acp_turns` (`activity_kind`, `activity_status`, `activity_observed_at`), and wait/question/blocker/review state.
- **Narrow layout, pagination, and fault isolation** switch below 84 columns to one active column with neighbor hints and counters. Truncated pages and pages beyond page 1 state that counts apply to loaded data only. Live refreshes follow the selected ID across stage transitions and mark prior data stale on disconnect. A board error keeps `Esc` return to the overview working.
- **Active request workspace files (`GET /v1/kanban/requests/{id}/files`)** run only while `ViewRequest` is open on an active `in_progress` request with fresh daemon connectivity, rate-limited (5s default) with at most one request in flight and without relying on `(HEAD, index mtime)` alone for uncommitted edits. The server verifies the ready worktree binding before and after reading Git within a 3s timeout and 512 KiB stream cap using `GIT_OPTIONAL_LOCKS=0` with disabled `fsmonitor`, external filters, and global config. Responses return up to 50 sanitized repository-relative paths without file contents or author attribution, hide `.git`, unsafe, control/BiDi, and sensitive names (`.env*`, keys, tokens, `secret`, `credential`), set `incomplete=true` whenever paths are hidden or truncated, distinguish unavailability from zero changes, and clear cached files immediately on disconnect, request closure, version/attempt/selection drift, or late responses.

### Request «Время и ревью» report (read-only)

Open **«Время и ревью»** from any active or completed request's detail view (`ViewRequest`) with `t` or `Enter`, and press `Esc` or `Backspace` to return to request details (and again to the main overview without losing feed selection). The report queries only the existing authenticated owner endpoints `GET /v1/stats/requests/{id}` (`artelctl stats request`), `GET /v1/stats/requests/{id}/reviews` (`artelctl stats reviews`), and bounded `GET /acp/v1/requests/{id}/decisions` (`artelctl requests decisions`) on demand for that single request, never across the main feed:

- **Time summary (non-additive categories)**: displays total duration (`flow.lead_time_ms` for completed requests, `flow.open_elapsed_ms` with `выполняется` for `in_progress`, `в очереди` for `todo`, or `состояние неизв.` for `unknown`), queue time (`Очередь до старта` or `В очереди` for `todo` from `flow.queue_time_total_ms` / `flow.queue_time_in_period_ms`), de-overlapped active ACP wall-clock time (`effort.total.wall_clock_active_ms`—also used in `ViewRequest`'s compact `Активно ACP` summary instead of summed parallel turns, with `effort.total.total_ms` shown separately as `сумма ходов` only when turns overlap), coordinator/developer role wall-clock split (explicitly marked as non-additive), and waits (`waits.owner_decision_wait_ms`, `waits.blocked_ms`, deduplicated union `waits.combined_human_wait_ms`, and `waits.overlap_ms` when decision waits and blocks overlap). Overlapping categories are never added together, and live overview ticks never mutate a frozen report snapshot's elapsed time independently of its server-computed waits/effort.
- **Tokens (strictly separate ACP vs `revmux`)**: shows exact integer `usage.total_tokens` with turn coverage (`reported/total ход.`) separately from `revmux.tokens` with round coverage (`reported/total раунд.`).
- **Card returns and owner-role records (request level)**: shows `quality.review_submissions`, `quality.review_returns` (`review -> development`), and `quality.rework_returns` (`review|testing|pull_request|release|done -> development`) at request level (press `c` or `Enter` to open the dedicated per-card comparison screen), alongside request-level owner-role counts separating request decisions (`request_decisions`: `owner_decisions_asked`, `owner_decisions_answered` recorded via owner-authenticated `requests answer`, and `owner_decisions_open_at_end`) from owner-authored channel messages (`request_channel` with `author = owner`: `owner_messages`, `confirmed_operational_recoveries` where `released_block = 1`, and `other_owner_contact_messages`, plus automatic setup recoveries when nonzero). These counts never infer that a human was behind an answer.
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

- **Stages, durations, returns, reopens, and unfinished intervals**: displays card lifecycle duration (`lead_time_ms` or ongoing `open_elapsed_ms` marked as an unfinished interval), dependencies, queue and dependency wait, developer active effort and tokens (keeping coordinator and final `revmux` strictly at request level), per-stage totals (`stage_time` with `Ревью карточки` separated from `revmux` and active stages marked `идёт сейчас`), review submissions, rework/review returns, reopens from `done` (`done -> development`), and the chronological transition list with per-interval durations (including the initial stage when `created_at` is known, and the current ongoing stage interval up to `window.as_of` when not clipped).
- **Verified revisions without speculation**: lists only revisions recorded on transitions that advanced past review into a verified/accepted stage (`testing`, `pull_request`, `release`, `done`), marking earlier accepted revisions as `[позже переоткрыта]` or `[позже возвращена]` after reopens/returns; candidate revisions submitted to `review` stay labeled `(кандидат)` on the transition entry and are never reported as verified revisions.
- **Independent errors, live refresh, and safety**: isolates `stats task` and `transitions` failures (rejecting empty/partial JSON rather than synthesizing zeros, retaining prior data with stale warnings, and capping automatic reads independently at 3 total attempts—initial read plus 2 backed-off retries—per unchanged state, resetting on manual `r` or reopening the view), refreshes unfinished or settling cards on the bounded live cadence while pausing behind `?` help, caches settled completed cards only when both the request and card are settled `done` without clipping, drops stale/out-of-order responses when switching cards, wraps cleanly on narrow terminals, and redacts owner secrets and terminal escapes.

### Agent time and token comparison (read-only)

Open **«Сравнение агентов»** from **«Время и ревью»** (`ViewRequestReport`) with `a`, refresh manually with `r`, and press `Esc` or `Backspace` to return to «Время и ревью» with scroll position and context preserved (leaving `c`/`Enter` card comparison and per-card history unchanged). The view is strictly read-only and queries existing authenticated owner endpoints on demand for that single selected request only—never per overview row—combining `GET /v1/stats/agents?request_id={id}` (`artelctl stats agents --request`), `GET /v1/stats/requests/{id}` (`artelctl stats request`), and `GET /v1/stats/requests/{id}/reviews` (`artelctl stats reviews`, reusing settled completed report caches when not forced):

- **Separated timing, phases, token types, and `revmux`**: separates request elapsed duration (`flow.lead_time_ms` / `flow.open_elapsed_ms`) from active ACP agent wall-clock duration (`totals.effort.wall_clock_active_ms`) and summed ACP turn duration (`totals.effort.total_ms`, used as the additive denominator for time shares), prompted work vs setup (`prompt_ms` / `setup_ms` and `prompted_turns` vs `setup_only_attempts`), ACP turns vs adapter-reported `model_calls` (never substituting `acp_turns` for `model_calls`), token kinds (`total`, `input`, `output`, `cached_read`, `cached_write`, and `thought` when reported), adapter-reported `cost` by currency (never fabricating cost from tokens), and external `revmux` duration/tokens (kept strictly outside ACP agent shares).
- **Role and profile/model shares with explicit completeness**: shows coordinator and developer role shares alongside every `(role, adapter, profile_key, configured_model, configured_level)` slice from `stats agents --request`. Unknown durations, missing token counters, and `int64` overflows are never rendered as `0` or `0%`; whenever any turn lacks duration or token data, shares explicitly state that they are calculated over known/reported turns only (`по изв.` / `от учт.` with `reported/total ход.`) alongside a completeness basis line.
- **Reliably attributed retries and recoveries**: displays turn-attributed automatic setup retries (`automatic_setup_retries`), automatic setup requeues (`automatic_setup_requeues`), confirmed owner turn unblocks (`confirmed_owner_unblocks`), and post-failure follow-up turns per role and per profile/model slice, while keeping request-level owner channel recoveries and owner decisions (`autonomy`) explicitly at the request level.
- **Failure isolation, staleness, and narrow screens**: validates raw JSON against empty/partial responses so missing sections never synthesize zeros, isolates `stats agents`, `stats request`, and `stats reviews` failures (retaining prior data with stale warnings on refresh failures and capping automatic retries independently at 3 attempts per unchanged request state, reset by `r` or reopening), pauses live polling behind `?` help, stops polling and caches once settled `done` with coherent snapshots, drops stale/out-of-order responses, wraps all lines cleanly on narrow terminals, and redacts owner secrets and terminal escape sequences.

### Acceptance and assistance overview (read-only)

Open **«Приёмка и помощь»** from **«Время и ревью»** (`ViewRequestReport`) with `p`, refresh manually with `r`, and press `Esc` or `Backspace` to return to «Время и ревью» with scroll position and context preserved (leaving `c`/`Enter` card comparison, per-card history, and `a` agent comparison unchanged). The screen is strictly read-only and queries existing published authenticated owner endpoints on demand for that single selected request only—never per overview row: `GET /v1/stats/requests/{id}` (`artelctl stats request`), `GET /v1/stats/requests/{id}/reviews` (`artelctl stats reviews`), and bounded request history only when needed against fresh usable metrics (`GET /acp/v1/requests/{id}/cards` for card titles when cards or active blockers exist, `GET /acp/v1/requests/{id}/cards/{card}/transitions` only for cards whose `rework_returns` exceed `review_returns`, `GET /acp/v1/requests/{id}/decisions` only when owner decisions exist, and `GET /acp/v1/requests/{id}/reviews` only when the coordinator is actively blocked to resolve review `stop_reason` and latest review details):

- **Separate card acceptance vs final review (`revmux` and `coordinator` modes)**: shows first-pass accepted cards (`first_pass_accepted_cards / reviewed_completed_cards` with rate when reviewed completed cards exist, plus unreviewed completed and open card counts), review submissions, review returns (`review -> development`), total rework returns, exact reopens from `done` (`done -> development`, kept distinct from `testing|pull_request|release -> development` via bounded transitions, or marked `н/д` with any confirmed lower bound when transitions fail, clip, disagree with `stats request`, or hit the read cap), and the named cards that were returned or reopened. Final request review is displayed in its own section from `stats reviews`, explicitly distinguishing `coordinator` mode (`review_required = false`, where `revmux` is not required) from mandatory `revmux` mode (`passed` with confirmed `gate_passed`, `failed`, `degraded`, `error`, `interrupted`, `pending`/`running`, or `0` rounds). Before request closure or whenever `stats request` and `stats reviews` disagree on request state, a `passed` round is shown as the latest recorded round without final approval (handling state disagreement before outdatedness and requiring `stats request`'s `window.as_of` to be strictly after the round anchor before treating open cards as proof that the round became outdated, reporting unconfirmed chronology otherwise, while still marking proven post-round open cards, completions, or transitions as outdated); once both snapshots agree on `done` with no active review round, the confirmed `passed` final review verdict is shown even while the coordinator's closing ACP turn is still settling (keeping settling warnings, autonomy caveats, live polling, and cache deferral active until `OpenTurns` reaches `0`); incomplete or duplicate round lists never produce a confident verdict.
- **Owner-credential records vs proven human participation**: displays request-level `autonomy` completion flags (`completed_without_recorded_owner_help`, `decision_free`, `confirmed_recovery_free`, distinguishing `done` requests with a missing flag from unfinished requests), owner-authenticated decisions (`request_decisions`, with bounded decision summaries and `live.waiting_for_owner` fallback when detailed history is unloaded or unavailable), and owner-authored channel messages (`owner_messages`, `confirmed_operational_recoveries`, `other_owner_contact_messages`) alongside confirmed ACP turn unblocks (`confirmed_owner_unblocks`, `follow_up_after_owner_unblock`) while explicitly stating that owner credentials alone do not prove human participation. Automatic daemon setup retries (`automatic_setup_retries`) and daemon-restart requeues (`automatic_setup_requeues`) are shown separately from owner recoveries, together with per-role/profile recovery locations from `stats request`'s `agents[]` (rejecting missing per-agent recovery counters without synthesizing zeros while keeping the request-level summary intact).
- **Simultaneous blockers and `external_completion` without delivery claims**: active blockers (`live.blocked`) remain prominently visible alongside any recorded `external_completion` (full claimed Git SHA wrapped cleanly on narrow terminals, declared `assistance_source`, server `observed.recorded_at`, and `observed.recorded_by_credential: "owner"`). For a blocked coordinator, the screen resolves whether a newer blocking `revmux` round superseded an older unblocked ACP turn fallback (using `resolveBlockerTarget` with latest review metadata and timestamps from bounded `/reviews` or `stats reviews` without inventing `stop_reason` from round numbers), suppressing stale ACP diagnostics/start time/duration when review blocking is confirmed while preserving reverse-order ACP blocks, developer blockers, and explicit caveats when review data is incomplete or stale. A recorded `external_completion` never clears a blocker, never closes the request, and is never presented as proof of delivery or autonomous acceptance; conversely, its absence is reported as `не зарегистрирована` without claiming proof that no external help occurred.
- **Cache policy, staleness, failure isolation, and narrow screens**: validates raw JSON so empty `{}` payloads, omitted or malformed `external_completion`, or missing `live.blocked`/`autonomy`/`reliability` fields are rejected instead of rendering zeros or "no help"; marks unfinished requests as preliminary (`н/д (запрос не завершён)`); qualifies stale or disagreeing snapshots so they never look like confirmed autonomous acceptance; preserves previously loaded history and metadata with stale markers when `stats request` fails on `r` and skips dependent history reads until metrics recover; isolates `stats request`, `stats reviews`, and bounded history failures with independent retry budgets (up to 3 total attempts per unchanged state—never bypassed by live metrics polling—reset by state changes, `r`, or reopening); pauses live polling behind `?` help and stops polling once settled `done`; caches settled `done` views, reusing settled `reviews` and consistent history on reopen while re-reading `stats request` whenever no immutable `external_completion` was cached yet so a post-closure `external_completion` appears on reopen without pressing `r`; wraps cleanly on narrow terminals (`40`–`80` cols), and redacts owner secrets and terminal escapes.

Untrusted text from daemon responses is sanitized against ANSI CSI/OSC/DCS/ESC, C0/C1 control, and BiDi override sequences before rendering; decision options and recommendations that differ only by whitespace or control characters are displayed in unambiguous quoted form with an explicit `[рекомендовано]` marker. Request, card, decision, channel, transition, and review reads use bounded pages with advancing cursors and automatic page-size backoff on oversized responses.

Run isolated PTY end-to-end acceptance (no live agents or global settings) with `make test-tui-e2e`.

## Implementation map and invariants

- `cmd/arteld` opens the store and starts workers for projects listed in its ACP config. `cmd/artelctl` sends owner or assignment-scoped operations over HTTP, including owner-only `artelctl projects register|list|readiness` (`cmd/artelctl/projects.go`). `cmd/arteltui` (`internal/tui`) is a standalone read-only Russian TUI over authenticated loopback HTTP (`GET` + bounded `/acp/v1/stream` SSE wakeups) with zero SQLite or write coupling. `cmd/artel-efficiency` (`internal/efficiency`) is a standalone offline read-only analyzer over saved `artelctl stats` / `requests reviews|transitions` JSON reports and summary tables with zero daemon, SQLite, HTTP, or credential coupling.
- `internal/app/project_readiness.go`: performs read-only owner project listing (`GET /v1/projects`) and non-executing local readiness diagnostics (`GET /v1/projects/{id}/readiness`) separating declared configuration, local Git/ACP/`revmux` checks, `unverified` conditions, and the local delivery boundary without leaking paths, config contents, or secrets.
- `internal/app/acp.go`, `internal/app/background_operations.go`, `internal/app/epic_research.go`, `internal/app/epic_research_queue.go`, `internal/app/review.go`, `internal/app/workspaces.go`, `internal/worktree` (including bounded read-only worktree path observation in `internal/worktree/activity.go`), `internal/revmuxrun`: run up to `max_concurrent_requests` (default `1`, max `8`) worker slots per configured project backed by unified fair ACP/`revmux`/background-operation claiming (`store.ClaimProjectWork`) with strict single-executor exclusivity per request, shared root capacity across re-registrations, and explicit kind-based dispatch (`BackgroundOperations`, currently `epic_research`), serialize per-request Git branch and linked worktree preparation and verified review tip-locked commits (`<canonical-data-dir>.worktrees/<request-id>`, `artel/request/<request-id>`), execute read-only epic research in ephemeral detached worktrees using the trusted adapter's native policy or explicitly configured Landlock and seccomp-BPF, verify checkout filesystem/admin identity and commit ancestry, execute isolated `revmux` rounds under `<canonical-data-dir>.reviews`, and run turns via `internal/acp` in the request checkout. Request, workspace binding, card, channel, decision, `request_reviews`, and `background_operations`/`epic_research_attempts` records in `internal/store` persist across adapter processes.
- `internal/local`: private XDG paths/overrides, credential checks and lifetime
  data-directory lock. Only numeric IPv4 loopback is accepted. No remote mode.
- `internal/domain`, `internal/app`, `internal/store`, `internal/requestevents`, `internal/notifications`, `internal/callbacks`, `internal/blockreactions`: validation and transactional
  SQLite ownership (schema v32, adding confirmed ACP attempt activity columns `activity_kind`, `activity_status`, and `activity_observed_at` on `acp_turns` over v31 `epic_research_attempts` mode/profile fingerprint, with overview and kanban read projections in `internal/store/overview.go` and `internal/store/kanban.go`, overview indexes, per-round review metrics, delivery groups, managed epic goals/versions/decisions/links, shared `background_operations` and `epic_research_attempts`, durable `request_events`, client-agnostic `request_notifications` / bindings / attempts, isolated opt-in `block_reaction_bindings` / `block_reactions` / `block_reaction_attempts`, [initiator callbacks](architecture/20261215-initiator-callback-receiver.md) with bindings and attempts, and [delivery boundaries](architecture/delivery-boundaries.md) `project_delivery_policies` / `request_delivery_policies` / `request_deliveries` / `request_delivery_attempts` alongside request and manual store state). Immediate transactions commit mutation, event and receipt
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

## Delivery and remaining acceptance

For the private pilot, build from the checkout with `make build`. Run `build/bin/arteld` in the foreground and use `build/bin/artelctl` from a second shell. Manual Pi observation requires the separately built extension and a compatible Pi. An ACP role uses the adapter configured for that project.

Run `make check` locally for full acceptance. The Go CI job checks formatting, lint, tests, races and compilation. Publication, installation and deployment require the owner's separate decision.
The ACP pilot schedules local request assignments. External passive notifications currently target `agterm` strictly in local `notify_only` mode via `artelctl notifications receive` (opaque signals via `agtermctl notify --target`, zero sensitive text in argv/banners/logs, exit `0` records `queued` rather than seen/confirmed, and live-session pilot evaluation remains separate). Terminal-independent block reaction (Epic 4a) runs opt-in scoped external agents via `artelctl block-reactions bind|agent|list|show|resolve|revoke` using deterministic advisory analysis over typed cause metadata (`make test-block-reactions-e2e`), without mutating underlying request work or bypassing `revmux` limits; live-pilot evaluation remains separate. Remote access, automatic MR verification and deployment remain outside the implemented contract.
Events/receipts are not pruned; snapshots are complete with a 32 MiB limit, and
mutations currently load/persist the full store snapshot: this is not a large-scale
or hardware-failure durability guarantee. External legacy installations/volumes
remain untouched; see [cleanup inventory](legacy-cleanup.md).
