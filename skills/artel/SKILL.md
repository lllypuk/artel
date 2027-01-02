---
name: artel
description: >-
  Install, verify, configure, upgrade, operate, and recover local Artel (artel, arteld, artelctl,
  arteltui) across Codex, Claude Code, agy, and Pi using install.sh and the unified CLI. Covers
  SHA256SUMS-verified installation and upgrades without sudo (with opt-in owner-approved --restart),
  artelctl init setup and live project attachment/binding updates without daemon restart, single-
  and multi-project autonomous requests (direct and coordinator modes), mandatory revmux review
  budget/continuation/pause handling, verifiable event delivery confirmation, read-only CLI/TUI
  monitoring, second-dialogue re-entry without callback hijacking, and unknown-outcome
  reconciliation.
---

# Artel — Portable Operator Skill

Use this skill from **Codex**, **Claude Code**, **agy**, or **Pi** when the owner gives you
`https://github.com/lllypuk/artel` or asks to install, upgrade, configure, run, inspect, or recover
Artel for local Git repositories.

All four clients use the exact same `install.sh` helper, `artel` facade, `artelctl` operator CLI,
and verified loopback HTTPS API. Keep dialogue, safety confirmations, and CLI invocations in this
skill; delegate install/upgrade/checksum/backup work to `install.sh` and environment probing,
private config generation, and project attachment to `artelctl init` / `artelctl`.

## Hard Safety & Privacy Boundaries

Enforce these rules without exception:

1. **Local verified result only**: autonomous work produces verified local Git commits on
   `artel/task/<card-id>` (`task_result_v1`) or `artel/request/<request-id>` (`review_flow_v1` /
   `direct`) inside private worktrees, or verified local artifacts in `workspace_mode: none` /
   `deliverable_kind: artifact` tasks. Never run `git push`, publish branches, open remote PRs/MRs,
   release, or deploy.
2. **Never start, stop, or restart `arteld` unprompted**: only the human owner starts `arteld`
   initially (never enable autostart, systemd units, cron jobs, or background daemons). During an
   upgrade or rollback, `install.sh` fails closed (`exit 3`) if `arteld` is running; only pass
   `--restart --yes` after **explicit owner confirmation** for that exact upgrade/rollback.
3. **One daemon per local owner**: never launch a second `arteld` with a different port, `--data-dir`,
   or `HOME`/`XDG_*` to work around a lock, version, or discovery conflict.
4. **Never leak secrets or dump raw credentials**: never read, print, copy, or pass
   `local-owner.token`, `--agent-file` grants, or adapter credentials in chat messages, shell
   arguments, URLs, or logs; let `artelctl` read private credential files internally. When checking
   database identity via `artelctl snapshot --json` (`{instance_id, event_seq, projects}`), capture
   stdout locally and retain only `instance_id` without dumping extra fields unnecessarily.
5. **Never touch host/user configs unprompted**: never use `sudo`, never modify shell RC files,
   desktop/terminal settings, unrelated repositories, live services, or global agent skill
   directories unless the owner explicitly authorizes the exact path (e.g. `--skill-dir`).
6. **Zero model execution during install or setup**: never launch agent adapters, models,
   `research`, or `revmux`, and never create trial projects, requests, branches, or worktrees
   while installing or running `artelctl init`.
7. **Never fabricate releases or artifacts**: discover published tags against
   `https://github.com/lllypuk/artel/releases` (e.g. `install.sh status --check-latest --json` for
   tag discovery only) and claim `SHA256SUMS` verification **only** after an installer run that
   actually downloaded/verified the release archive or an explicit `sha256sum -c` check against
   `SHA256SUMS`.
8. **Never blindly retry unknown outcomes**: after a disconnect, timeout, or HTTP `5xx`, stop,
   verify `instance_id` from `artelctl snapshot --json` still matches the original database,
   reconcile actual state first, never mint a new operation, and replay only with the exact
   original `--request-id` UUID and identical payload (`--replay-only` for live `init`/`attach`).
9. **Opt-in callbacks only, zero hijacking**: never enable initiator callbacks (`callbacks bind`,
   `callbacks receive`) without explicit owner consent, and never overwrite another dialogue's
   active callback binding.

## Release & Compatibility Facts

- **Current pure-Go release (`v0.9.4`, SQLite schema v52):** installs 4 pure-Go binaries
  (`artel`, `arteld`, `artelctl`, `arteltui`) with zero Node/Pi build dependencies.
  - All 4 binaries report matching `--version` (e.g. `artelctl 0.9.4`).
  - New `coordinator`-mode requests default to **`task_result_v1`** (per-task isolated Git
    worktrees/branches `artel/task/<card-id>`, immutable `card_results`, per-card mandatory
    `revmux` review budgets/continuations/pauses, optional explicit `--review-policy mvp` with
    server-persisted `TaskSpec` contracts, grounded `v2` repeat-cause detection & intra-round
    grouping, and per-card repeat-cause auto-stops cleared via `review-repeat-clear --strategy`,
    per-card checks & MR publication boundaries, and optional non-Git `workspace_mode: none` /
    `deliverable_kind: artifact` tasks).
    `execution_mode: direct`, explicit `--protocol review_flow_v1`, and pre-v0.9.0 requests keep
    `review_flow_v1` unchanged.
  - Existing v51 SQLite databases upgrade non-destructively in place to v52 without `DROP TABLE`;
    pre-v52 binaries fail closed on v52 databases, so upgrade all 4 binaries together.
  - If upgrading from pre-v0.8.6, remove any legacy `--observer-socket` flag from `arteld` startup
    commands (`install.sh --restart` strips it automatically).
  - `GET /v1/snapshot` returns `{instance_id, event_seq, projects}` (legacy `tasks`/`queues`,
    `pi-observer`, `merge-train`, `delivery-groups`, `artel-efficiency`, and secondary TUI report
    screens were pruned in `v0.8.6`; all server/CLI `artelctl stats` and `artelctl flow` commands
    remain active).
- **Legacy `v0.1.0` compatibility:** public `v0.1.0` did **not** include `artelctl init`, named
  ACP profile catalogs, live `projects attach`, `artel`, or `arteld --version`. If `v0.1.0` is
  detected, explain this and upgrade first via `install.sh` before attempting `init` (note:
  `install.sh rollback` targets 4-binary `v0.8+` backups; rolling back to `v0.1.0` or across a
  SQLite schema bump requires manually restoring the pre-upgrade binaries together with a matching
  pre-upgrade `--data-dir` backup).

## Workflow 1 — Check, Install, Upgrade, or Roll Back with `install.sh`

Use `install.sh` (from a local Artel checkout or downloaded from
`https://raw.githubusercontent.com/lllypuk/artel/main/install.sh` after inspecting it). Every
subcommand supports `--json` for deterministic agent parsing.

### Step 1 — Read-only status check (always run first)

```sh
./install.sh status --check-latest --json
```

(Or if `install.sh` is not yet downloaded, inspect `command -v artel arteld artelctl arteltui || true`,
`artelctl --version`, and `artelctl status --json`.)

Check the returned JSON:
- `installed`: current versions of `artel`, `arteld`, `artelctl`, `arteltui` in `bin_dir` (`~/.local/bin`).
- `bin_dir_in_path`: whether `bin_dir` is in `PATH`.
- `daemon`: `state` (`stopped`, `running`, or `ambiguous`), `pid`, and `instance_id`.
- `latest_release` and `latest_backup`.

### Step 2 — Fresh install or upgrade (after owner approval)

`install.sh` always downloads `SHA256SUMS` and `artel-<ver>-linux-<arch>.tar.gz` over HTTPS into a
private `0700` temp directory, verifies the exact `SHA256SUMS` digest **before** extracting, checks
archive entries against path traversal and symlinks, verifies all 4 staged binaries report the
expected `--version`, backs up existing binaries into `${XDG_DATA_HOME:-$HOME/.local/share}/artel/backups/`,
and swaps binaries atomically without `sudo`.

```sh
# Install latest published GitHub release (or pin --version v0.9.4):
./install.sh install --json

# Upgrade when arteld is stopped (fail-closed exit 3 if arteld is running):
./install.sh upgrade --json

# Upgrade with explicit owner-approved graceful restart of local arteld:
# (ONLY pass --restart --yes after the human owner confirms restarting arteld!)
./install.sh upgrade --restart --yes --json

# Offline / local alternatives:
./install.sh install --from-tarball /path/to/artel-0.9.4-linux-amd64.tar.gz --sha256sums /path/to/SHA256SUMS --json
./install.sh install --from-source /abs/path/to/artel-checkout --json
```

- **When `arteld` is running and the owner did NOT approve `--restart`:** `install.sh` exits `3`
  (`reason: "daemon_running"`) without touching binaries. Ask the owner to either stop `arteld`
  manually and back up `artel.sqlite` / `local-owner.token`, or explicitly approve `--restart`.
- **With `--restart --yes` (owner-approved):** `install.sh` acquires a per-`bin-dir` lock, verifies
  a single local owner `arteld` PID holding the exclusive `flock` on `owner.lock`, captures its
  original arguments, non-secret path/scope environment variables, and database `instance_id` before
  stopping it, snapshots the stopped `artel.sqlite` into the backup directory, swaps in verified new
  binaries, restarts `arteld` with preserved flags (stripping legacy `-observer-socket` /
  `--observer-socket`), verifies `artelctl status --json` and matching `instance_id`, and
  **automatically stops the replacement and restores previous binaries + stopped DB snapshot** if
  startup or `instance_id` verification fails (reporting `"recovered": true|false` in JSON).
- **Explicit rollback:**
  ```sh
  ./install.sh rollback --json
  # Or with owner-approved restart:
  ./install.sh rollback --restart --yes --json
  ```
  (Manual `rollback` restores the latest complete 4-binary backup matching `--bin-dir` without
  overwriting post-upgrade SQLite data; if rolling back across a SQLite schema bump, stop `arteld`
  and restore a matching pre-upgrade `--data-dir` backup alongside the older binaries.)
- **Optional agent skill inspection & per-client update (explicit owner approval required per `--skill-dir`):**
  Different agent clients keep separate skill copies (for example `~/.gemini/skills/artel`,
  `~/.codex/skills/artel`, `~/.claude/skills/artel`, or a Pi skill directory). Updating one client
  never updates the others, and an agent must **never** update other clients' skill directories
  automatically. Check each existing directory read-only first (`./install.sh status --skill-dir <DIR> --json`
  and compare `<DIR>/SKILL.md` against the current release/checkout), report which client copies are
  stale, and update each explicit `--skill-dir` separately **only** after the owner approves that path:
  ```sh
  ./install.sh install-skill --skill-dir "$HOME/.gemini/skills/artel" --json
  ./install.sh install-skill --skill-dir "$HOME/.codex/skills/artel" --json
  ./install.sh install-skill --skill-dir "$HOME/.claude/skills/artel" --json
  # Or combine with install/upgrade via --skill-dir <APPROVED_DIR>
  ```

## Workflow 2 — Inspect, Configure, and Attach Projects (`artelctl init`)

Delegate all environment probing, private `acp.json` generation, and live attachment to
`artelctl init` (or `./install.sh setup -- ...`). Never hand-edit `acp.json` when `init` can
generate and validate it.

### Step 1 — Read-only preview (always run first)

```sh
./install.sh setup -- --json --root /abs/path/to/repo
# Equivalent direct command:
artelctl init --json --root /abs/path/to/repo
```

Zero files written, zero daemons started, zero models/`research`/`revmux` executed. Summarize from
the JSON:
- `daemon.state` (`not_running`, `running`, `discovery_error`) and `acp_config_loaded`.
- `workspace.git_root`, `head_revision`, `object_format`, and `workspace.issues`.
- Detected adapters: `codex` (`codex` + `codex-acp`), `claude` (`claude-agent-acp` — plain `claude`
  is not ACP), `agy`, `pi` (`openma-pi-acp` — plain `pi` is not ACP), plus `revmux`.
- Recommended team (`coordinator` + `developer`, or `--direct-only` without a coordinator),
  `review_mode` (defaults to mandatory `revmux` on live attach when `review_profiles` exist; opt out
  explicitly with `--review-mode coordinator`), optional `--delivery-checks NAME`, optional native
  research (offline preparation uses `--with-research --research-model <EXACT_MODEL_ID>`; live
  attachment selects an existing profile with `--research <PROFILE_NAME>`), and explicit
  `limitations` / `unverified` items (provider login, quotas, and model availability are never
  checked or guessed during `init`). Note: `./install.sh setup -- ...` forwards `artelctl init`
  output and exit codes directly (where exit `3` means live attach succeeded with `ready: false`).

Ask the owner only for `missing_inputs` (exact model IDs — never guess them) and any unapproved
options before `--apply`.

### Step 2A — Cold start (no running `arteld`)

Omit `--approve-attach` and `--request-id` when `arteld` is not running:

```sh
artelctl init --json --apply \
  --root /abs/path/to/repo \
  --coordinator codex --coordinator-model <EXACT_MODEL_ID> \
  --developer agy --developer-model <EXACT_MODEL_ID> \
  --review-mode revmux --max-concurrent 2
```

Confirm `"status": "prepared"` and `"prepared.config_valid": true`. Give the owner:
1. `prepared.login_steps` (private role `HOME` sign-in, never pasting tokens in chat).
2. If `review_mode: "revmux"`, reminder to provision `revmux` review profiles in its config dir.
3. The exact `prepared.manual_start_shell` command to start `arteld` in their own terminal (never
   fall back to bare `arteld` if empty).

Wait until the owner confirms `arteld` is running, verify `artelctl status --json` and save
`instance_id` from `artelctl snapshot --json`, then continue to Step 2B.

### Step 2B — Live attach to a running `arteld` (zero restart)

Never restart a running `arteld` just to add a project. Inspect available trusted profiles first:

```sh
artelctl projects profiles
```

Always carry ALL owner-agreed non-default flags (`--review-mode`, `--review`, `--max-concurrent`,
`--research`, `--delivery-checks`) into both preview and apply so nothing silently falls back to
defaults:

1. **Live read-only preview first** with all agreed flags and check `blockers == []`,
   `missing_inputs == []`, `workspace`, `team`, and profile digests.
2. **Generate and record `<ATTACH_UUID>` BEFORE calling apply**, pinning exact previewed Git
   identity (`--expected-head`, `--expected-repo-common-dir`, `--expected-object-format`) and
   profile `*-version` digests:
   ```sh
   artelctl init --json --apply --approve-attach \
     --root /abs/path/to/repo \
     --expected-head <PREVIEWED_HEAD_SHA> \
     --expected-repo-common-dir <PREVIEWED_REPO_COMMON_DIR> \
     --expected-object-format <PREVIEWED_OBJECT_FORMAT> \
     --request-id <ATTACH_UUID> \
     --coordinator <COORD_PROFILE> --coordinator-version <COORD_VER> \
     --developer <DEV_PROFILE> --developer-version <DEV_VER> \
     --review-mode revmux --review <REV_PROFILE> --review-version <REV_VER> \
     --max-concurrent 2
   ```
   (For an already-registered unbound project, pass `--project <PROJECT_UUID>` without `--name`.)
3. **Verify returned JSON** (`status` is `attached` or `already_configured`, `readiness.ready == true`,
   and profile/review/concurrency settings match). If an unknown outcome occurs (timeout/5xx/lost
   stdout), verify `instance_id`, inspect `projects list` / live preview, and replay ONLY with
   `--replay-only` plus the exact original `--request-id`, `--expected-head`, and selector.

### Step 2C — Live binding updates without restart (`projects update-binding`)

To add `revmux`, attach/clear `--delivery-checks`, switch `--developer`/`--coordinator`, or change
`--max-concurrent` on an already-bound project with no open autonomous work, read **both**
`configured.binding_version` and `project.version` from `projects readiness` (changing
`--review-mode` requires `--expected-project-version` alongside `--expected-binding-version`):

```sh
artelctl projects readiness --project <PROJECT_UUID>   # read configured.binding_version and project.version
artelctl projects update-binding \
  --project <PROJECT_UUID> \
  --expected-binding-version <BINDING_VER> \
  --expected-project-version <PROJECT_VER> \
  --review-mode revmux --review <REV_PROFILE> \
  --request-id <UPDATE_UUID>
```

## Workflow 3 — Submit, Monitor, and Control Requests

### Everyday owner CLI (`artel`)

- `artel` (no args) / `arteltui`: Kanban-first Russian TUI (`Esc` → overview, `v` → `Request → RequestCard`
  tree, `d`/`в` → read-only unified diff, `z`/`я` → 7-day vs all closed tasks, `i` → Inbox,
  `--write` → opt-in confirmed owner answers / `w` follow-up / `s` switch-executor).
- `artel run [--team] [--review-mode revmux|coordinator] [--review NAME] [--delivery-checks NAME] "goal"`:
  submits a `direct` (default) or `coordinator` (`--team`) request in the current repo.
- `artel status [--all] [--closed recent|all]`: read-only board (`0 POST`) with unified `#N` task
  and card numbers and compact stop-reason diagnostics (`↳ ...`).
- `artel diff N [--chain] [--json]`: read-only unified diff by request or card `#N`.
- `artel accept N`: strictly read-only checkout verification + exact `git merge` command by full SHA.
- `artel rework N "goal"`: creates a `follow-up` strictly from a `done` request (`0 POST` otherwise).
- `artel retry N --agent PROFILE`: explicit `switch-executor` (card `#N` targets that exact card).

### Operator CLI (`artelctl`) — single and multi-project submissions

Before mutating or replaying, confirm reachability (`artelctl status --json`), verify `instance_id`
from `artelctl snapshot --json`, confirm `artelctl projects readiness --project <PROJECT_UUID>` exits
`0`, check existing pages via `artelctl requests list --project <PROJECT_UUID>`, and save a fresh
lowercase `--request-id <CREATE_UUID>` before submitting:

```sh
artelctl requests create \
  --project <PROJECT_UUID> \
  --mode direct \
  --goal "<CLEAR_SCOPED_GOAL>" \
  --expected-head <FULL_SHA> \
  --request-id <CREATE_UUID>
```

Use the server-assigned `.id` (`<REQUEST_UUID>`, distinct from `--request-id`) for all follow-up
commands. On multi-project runs, validate every project independently against owner-approved roots,
profiles, sandbox requirements, and `review_mode`; if one project fails a check, stop only that
project and report a clear partial result.

### Read-only inspection & metrics

```sh
artelctl requests show --request <REQUEST_UUID>
artelctl requests cards --request <REQUEST_UUID> --format text
artelctl requests channel --request <REQUEST_UUID>
artelctl requests decisions --request <REQUEST_UUID>
artelctl requests reviews --request <REQUEST_UUID>
artelctl requests review-budget --request <REQUEST_UUID>
artelctl requests checks --request <REQUEST_UUID>
artelctl requests tech-ops list --request <REQUEST_UUID>
artelctl requests result --request <REQUEST_UUID> --format text
artelctl stats request --request <REQUEST_UUID> --format text
artelctl stats flow --project <PROJECT_UUID> --bucket day
```

### Owner decisions, review budget, pause, and verifiable events

- **Owner decisions (`requests answer`):** show the exact question, scope, verbatim options, and
  recommendation; call `artelctl requests answer` only with the owner's chosen exact option:
  ```sh
  artelctl requests answer --request <REQUEST_UUID> --decision <DECISION_UUID> --choice "<EXACT_OPTION>" --request-id <ANSWER_UUID>
  ```
- **Exhausted mandatory `revmux` rounds (v0.8.4–v0.8.5):** never bypass mandatory review or reset
  history. Inspect `artelctl requests review-budget --request <REQUEST_UUID>` first to read the exact
  candidate `--card-version` values (required for integrated multi-card work), latest review ID,
  active block event ID, and active pause ID, then choose one explicit owner-approved path:
  - Grant bounded `+1` continuation on a verified revision (up to 3 grants / ceiling 8; include every
    candidate `--card-version <CARD_UUID>@<VER>` for multi-card requests, `--expected-block-event-id`
    when blocked, `--expected-review-id` when unblocked or when retrying an incomplete round while
    blocked — both flags are required together in the latter case — and `--expected-pause-id` when
    paused):
    `artelctl requests review-continue --request <UUID> --revision <SHA> --verification "<TEXT>" --reason "<TEXT>" [--card-version <CARD_UUID>@<VER> ...] [--expected-block-event-id <EVT>] [--expected-review-id <REV>] [--expected-pause-id <PAUSE>] [--decision-id <DEC> --choice "<OPT>"]`
  - Pause escalation or allow local rework iterations without repeated coordinator `ask` (pass
    `--expected-block-event-id <EVT>` in addition to `--expected-review-id <REV>` whenever a review
    block is currently active, and pass `--expected-pause-id <PAUSE>` when changing the mode of an
    already-active pause such as `local_rework` → `paused`; omit `--expected-pause-id` when creating
    the first pause):
    `artelctl requests review-pause --request <UUID> --mode local_rework|paused --expected-review-id <REV> [--expected-block-event-id <EVT>] [--expected-pause-id <PAUSE>] --reason "<TEXT>" [--decision-id <DEC> --choice "<OPT>"]`
    and resume later with `artelctl requests review-resume --request <UUID> --expected-pause-id <PAUSE>`.
  - Externally close a blocked or idle review-exhausted request with recorded `external-completion`
    (pass the exact full lowercase hex `--revision` from `external_completion.claimed.revision` plus
    either `--block-event-id` or `--expected-review-id`):
    `artelctl requests close-external --request <UUID> --revision <FULL_SHA> (--block-event-id <EVT> | --expected-review-id <REV>) --reason "<TEXT>"` (records `closed_external` with `result: null`, never `done`; confirm delivery separately via `artelctl flow confirm` if applicable).
- **Per-task deliverables & non-Git projects (`task_result_v1`, v0.9.0+):** for `task_result_v1`
  requests (default for new `coordinator` requests; pass `--protocol review_flow_v1` to opt into
  legacy shared-branch mode, or `--review-policy mvp` on `requests create` / `artel run --team`
  to opt into explicit MVP review policy and per-card repeat-cause stops), pass `--card <CARD_UUID>`
  on `card-results`, `reviews`, `review-budget`, `review-continue`, `review-pause`,
  `review-resume`, `review-repeat-clear`, `checks`, `run-checks`, `deliveries`, `delivery`, and
  `delivery-resolve` to inspect or act on an individual task's immutable result without affecting
  sibling tasks. Non-Git projects register with `artelctl projects register --workspace-mode none`
  (incompatible with `--review-mode revmux`).
- **Verifiable initiator event stream & durable delivery ACK (v0.8.3+):** `--until attention`
  requires `--request <REQUEST_UUID>` and a dedicated private `--cursor-file`. Omit `--kind`
  for all four attention events: `decision_requested`, `work_blocked`, `review_candidate_ready`,
  and `request_completed`. A single comma-separated `--kind` filter is optional; the cursor can
  advance past excluded events. Use a separate cursor for each subscription. Reconcile open
  decisions and request state before resuming after a filter change. `request_closed_external`
  is not an attention event; check `requests show` or `requests events` separately.
  The watch stops at the first matching event. After handling it, resume with the same cursor
  unless the request is terminal. Confirm delivery only after verifying actual receipt:
  ```sh
  artelctl requests watch --request <REQUEST_UUID> --until attention --consumer <CONSUMER> --cursor-file /private/dir/cursor.json
  artelctl requests event-deliveries --consumer <CONSUMER> --state unconfirmed
  artelctl requests confirm-event-delivery --event <EVENT_UUID> --consumer <CONSUMER> --delivery-ref <REF>
  ```

## Workflow 4 — Second-Dialogue Re-entry, Callbacks & Recovery

1. **Verify `instance_id` first, then read complete paginated state:**
   - For `requests list|cards|channel|decisions|transitions|reviews`: advance `--after <next_after>`
     while `next_after != 0`.
   - For `callbacks list`: advance `--after <next_after>` **only** while `has_more == true` and
     `next_after` increases (it echoes the input cursor on empty final pages).
2. **Callbacks non-hijacking:** inspect `artelctl callbacks binding --request <UUID>` first. Never
   overwrite another dialogue's active binding without explicit owner consent and `--expected-version`.
3. **Unknown outcomes (timeout / disconnect / HTTP 5xx):** stop, verify `instance_id`, read current
   state, and replay only with the exact original `--request-id` and identical payload (`--replay-only`
   for `init --apply --approve-attach`).
4. **Unknown callback/notification (`state: "unknown"` / `daemon_restart`):** confirm the old
   receiver process exited and check whether the target actually received the message before running
   `callbacks resolve` or `notifications resolve` with `--expected-version`.
5. **Blocked ACP turn (`work_blocked`):** inspect `requests show`, `cards`, `channel`, `reviews`,
   `review-budget`, and the worktree Git state before sending an owner unblock message via
   `artelctl requests message --request <UUID> --recipient <PARTICIPANT> --text "..."` or switching
   executors via `artel retry` / `artelctl requests switch-executor`.

## References

These relative links assume the source checkout layout. A standalone `install-skill` copy
only includes `SKILL.md`. In that case resolve the paths below from `skills/artel/` in a
trusted Artel checkout matching the running version, not from the client skill directory.

- Standalone install/setup/upgrade helper: [install.sh](../../install.sh)
- Repository entry point: [README.md](../../README.md)
- Detailed CLI, upgrade, `init`, and recovery guide: [docs/development.md](../../docs/development.md)
- Terminal UI (`artel` / `arteltui`): [docs/tui.md](../../docs/tui.md)
- Validated HTTP OpenAPI 3.0.3 contract: [api/openapi.yaml](../../api/openapi.yaml)
