---
name: artel
description: >-
  Install, verify, configure, operate, and recover local Artel (arteld, artelctl, arteltui)
  across Codex, Claude Code, agy, and Pi using the unified CLI. Covers safe release/SHA256SUMS
  verification without sudo, artelctl init setup and live project attachment without daemon
  restart, independent single- and multi-project autonomous requests on one daemon, read-only
  monitoring in CLI and TUI, second-dialogue re-entry without callback hijacking, and
  unknown-outcome reconciliation.
---

# Artel — Portable Operator Skill

Use this single skill from **Codex**, **Claude Code**, **agy**, or **Pi** when the owner gives you
`https://github.com/lllypuk/artel` or asks to install, configure, run, inspect, or recover Artel
for a local repository.

All four clients share the exact same `artelctl` CLI and verified loopback HTTPS API. Keep
dialogue, safety confirmations, and CLI invocations in this skill; delegate environment probing,
private configuration generation, and project attachment logic to `artelctl init` and `artelctl`.

## Hard Safety & Privacy Boundaries

Always enforce these rules without exception:

1. **Local verified Git revision only**: autonomous work produces a verified local Git commit on
   `artel/request/<request-id>` inside a private worktree. Never run `git push`, publish branches,
   open remote PRs/MRs, release, or deploy.
2. **Never auto-start or restart `arteld`**: only the human owner starts, stops, or restarts
   `arteld` manually in their terminal. Never enable autostart, systemd units, cron jobs, or
   background daemons from this skill or `init`.
3. **One daemon per local owner**: never launch a second `arteld` with a different port, `--data-dir`,
   or `HOME`/`XDG_*` to work around a lock, version, or discovery conflict.
4. **Never leak secrets or dump full snapshots**: never read, print, copy, or pass
   `local-owner.token`, `--agent-file` grants, observer/delivery tokens, or adapter credentials in
   chat messages, shell arguments, URLs, or logs; let `artelctl` read private credential files
   internally. Whenever checking database identity with `artelctl snapshot --json`, capture its
   stdout locally without printing it to the terminal, chat, or logs, parse the JSON, and retain
   only `instance_id`; if safe local capture or verification is not possible, stop.
5. **Never touch real host/user config unprompted**: never use `sudo`, never modify the user's
   global skills, shell RC files, desktop/terminal settings, unrelated repositories, or live
   services.
6. **Zero model execution during install or setup**: never launch agent adapters, models,
   `research`, or `revmux`, and never create trial projects, requests, branches, or worktrees
   while installing or running `artelctl init`.
7. **Never fabricate releases or artifacts**: do not invent release tags, archive filenames, or
   claim unreleased features are published.
8. **Never blindly retry unknown outcomes**: after a disconnect, timeout, or ambiguous error,
   stop, verify `instance_id` from `artelctl snapshot --json` (without printing the full snapshot)
   still matches the original database, reconcile actual state first, never create a new
   operation, and reuse the exact `--request-id` UUID and identical payload only when confirming
   or replaying an uncertain mutation.
9. **Opt-in callbacks only, zero hijacking**: never enable real initiator callbacks (`callbacks bind`,
   `callbacks receive`) without explicit owner consent, and never overwrite another dialogue's
   active callback binding from a second dialogue.

## Workflow 1 — Check, Install, or Upgrade Artel Safely

Before downloading or building anything, inspect what is already installed locally:

```sh
command -v artelctl arteld arteltui || true
artelctl --version
artelctl init --help
artelctl status --json
```

### Version and release compatibility facts

- Public release **`v0.1.0`** does **not** include `artelctl init`, named ACP profile catalogs, or
  live `projects attach`. If `v0.1.0` is already installed on the host, explain this limitation
  explicitly and do not try to run `artelctl init` or `artelctl projects attach` (or promise
  live multi-project attachment) against `v0.1.0`.
- The v0.8.6 release reports **`0.8.6`** (`artel --version`, `arteld --version`, `artelctl --version`, `arteltui --version`), builds purely in Go with zero Pi/Node dependencies, and prunes unused legacy contours (`pi-observer`, manual `domain.Task` CRUD/results/reviews/`revmuximport`, legacy `/v1/tasks/*`/`/v1/events`/`/v1/stream`, `merge-train`, `delivery-groups`, `artel-efficiency`, and 6 unused TUI report/flow views) while slimming `GET /v1/snapshot` to `{instance_id, event_seq, projects}`, keeping all historical SQLite v49 tables non-destructively readable without `DROP TABLE`, and preserving all active `requests`, `acp`, `revmux`, `tech-ops`, `acceptance_checks`, `delivery_checks`, `artelctl stats`/`flow`, `callbacks`, `notifications`, `block-reactions`, and Kanban/Overview/Inbox/Details/Diff TUI flows — on top of v0.8.5 durable owner review pause and local rework mode (schema v49 `request_review_pauses`: `POST`/`DELETE /acp/v1/requests/{request}/reviews/pause`, `artelctl requests review-pause|review-resume`, optional atomic answering of review-bound coordinator `ask --review-id` decisions, durable `review_candidate_ready` events for `watch`/`event-deliveries`/`confirm-event-delivery`, enriched `review-budget` with candidate revision/range/`active_turn`/`available_actions_after_turn`, and Kanban/`artel status`/TUI surfacing), bounded owner-audited mandatory review continuation and budget diagnostics (schema v48 `request_review_grants`: `GET /acp/v1/requests/{request}/reviews/budget`, `POST /acp/v1/requests/{request}/reviews/continue`, `artelctl requests review-budget|review-continue`, optional `review_budget` on `requests show`, direct-mode owner `move --review-action rework` on exhausted failed/incomplete reviews, and grant-inclusive effective max ceiling `8`), owner `close-external --expected-review-id` for idle unblocked requests whose mandatory review budget is exhausted, and accurate `live.blocked` attribution in `stats request|project`, role-scoped Codex ACP 2.13.0 MCP permission correlation and privacy-safe `no_handoff` turn diagnostics, verifiable per-consumer initiator event delivery confirmation (schema v47: `GET /acp/v1/events/deliveries`, `POST /acp/v1/events/{event}/confirm-delivery`, `artelctl requests event-deliveries|confirm-event-delivery`, `--kind`/`--consumer` on `requests watch`), and structured `revmux` failure stage diagnostics (`diagnostic` on non-passed reviews + optional `idle_timeout_seconds`/`hard_timeout_seconds` on `ReviewConfig` and `request_reviews.max_rounds`), live durable ACP project binding updates (`PATCH /v1/projects/{id}/binding`, `artelctl projects update-binding`, `binding_version` in `readiness`, and `upgrade_review_mode` on `attach`), default mandatory `review_mode: "revmux"` when `review_profiles` are configured in `artel run` and live `artelctl init` (with explicit `--review-mode coordinator` opt-out and `--delivery-checks NAME` opt-in), coordinator ACP `tech-ops` prompt guidance with privacy-safe verifier names, and compact stop-reason diagnostics (`↳ ...`) in `artel status`, unified monotonic `#N` numbering across requests and coordinator cards (schema v46; `GET /v1/requests/by-number/{short_id}` resolving both `kind: "request"` and `kind: "card"`, skipping duplicate numbers for hidden `direct` 1:1 cards, unique `#N` badges on Kanban cards with parent `#M` context, and card-aware `artel retry`/`diff`/`accept`/`rework`/`status`), the unified `artel` entrypoint (embedded Kanban TUI with no args; `artel run`/`status`/`diff`/`accept`/`rework`/`retry`), 7-day closed-task auto-hide (`closed=recent|all`, read-only `z`/`я` toggle), read-only unified diff (`GET /v1/requests/{id}/diff`, `d`/`в` hotkey), `delivery_stage` indicators, and Kanban `--write` `w`/`s` actions alongside `artelctl init` (including `--direct-only`), `projects profiles|attach|update-binding|register|list|readiness|preflight|smoke|worktrees` (with owner-only `last_smoke` in `readiness`),
  ordinary `requests` (with `--mode direct|coordinator`, creation-time base pinning, optional `--expected-head`, `--require-plan-approval` via trusted native research, trusted daemon `submit-candidate` / MCP `artel_submit_candidate`, typed `requests tech-ops list|run|retry` with `--profile`, `--review-scope chain` on follow-up `request-review`, `operations` in `stats project|request`, and per-request `switch-executor`) across one or more attached projects on a single daemon,
  opt-in `callbacks`/`notifications`, and shared `arteltui`/`artel` TUI (Kanban-first with `#N` badges, split `Выполнено`/`Закрыто извне`/`Отклонено` counts, displaying Artel version, read-only by default including unified diff, explicit `--write` for owner Inbox/answers/rework/switch-executor).
- Check the actual published releases on `https://github.com/lllypuk/artel/releases` (and their
  `SHA256SUMS` asset) before recommending any download. Never guess a release tag or archive name.

### Case A — A compatible published release with `SHA256SUMS` exists

Ask the owner before downloading or installing. If approved:

1. **Preserve existing installation and data**:
   - Check whether `arteld` is already running (`artelctl status --json` or process list). If an
     older `arteld` is running, do **not** replace binaries underneath it or start a second daemon:
     ask the human owner to stop the existing `arteld` manually and back up its `--data-dir`
     (`artel.sqlite`) and `--token-file` before upgrading.
   - Keep copies of the previous `arteld`, `artelctl`, and `arteltui` binaries until the upgrade is
     verified.
   - Install only into a user-local directory such as `$HOME/.local/bin` (no `sudo`).
2. **Verify checksums before unpacking**:
   - Download the exact release archive matching the host OS/architecture and the release's
     `SHA256SUMS` into a fresh temporary directory (`mktemp -d`).
   - Verify integrity **before** extracting, confirming the exact archive filename appears in
     `SHA256SUMS` and prints `OK`:
     ```sh
     sha256sum -c --ignore-missing SHA256SUMS
     ```
   - Abort immediately if `SHA256SUMS` is missing, does not list the downloaded archive, or fails
     verification.
3. **Upgrade the full binary set together**:
   - Place `arteld`, `artelctl`, and `arteltui` (and update any explicit `artelctl` path referenced
     in `--acp-config` if needed) into the chosen user-local bin directory.
   - Verify versions and command availability:
     ```sh
     artelctl --version
     artelctl init --help
     artelctl projects --help
     ```
   - After the human owner restarts `arteld` manually with the preserved `--data-dir` and
     `--token-file`, verify `artelctl status --json`, confirm `instance_id` from
     `artelctl snapshot --json` (without printing the full snapshot), and check existing bindings
     before deleting backups.

### Case B — No compatible published release exists (e.g., only `v0.1.0` is published)

Stop safely — do **not** install `v0.1.0` expecting `artelctl init` or live `projects attach`, and
do **not** pretend a newer release is available. Report the exact findings to the owner and offer
two explicit options:

1. **Stop here** and wait for a published release containing `artelctl init`.
2. **Build locally from a verified local Git checkout** of `https://github.com/lllypuk/artel` (only
   with owner approval; requires Go `1.27.5`, `make`, and Python 3; `golangci-lint 2.16.0` for
   `make lint`):
   ```sh
   make build
   ./build/bin/artelctl --version
   ./build/bin/artelctl init --help
   ```
   With explicit owner approval, copy `build/bin/arteld`, `build/bin/artelctl`, and
   `build/bin/arteltui` to a user-local directory (e.g. `$HOME/.local/bin`, without `sudo`) while
   preserving any prior binaries.

## Workflow 2 — Inspect and Set Up a Project via `artelctl init`

Delegate all detection, config validation, and live attachment to `artelctl init`. Never write
`acp.json` by hand when `artelctl init` can prepare and validate it.

### Step 1 — Read-only preview (always run first)

```sh
artelctl init --json --root /abs/path/to/repo
```

This command writes zero files, starts no daemon, creates no projects/requests/worktrees, and runs
zero adapters, models, `research`, or `revmux`.

From the returned JSON, present a concise summary to the owner:

- **Installation & daemon**: binary versions/paths, `daemon.state` (`not_running`, `running`, or
  `discovery_error`), `acp_config_loaded`, and whether the repository is already configured.
- **Repository**: canonical `workspace.git_root`, `head_revision`, `object_format`, and any
  `workspace.issues`.
- **Detected agents & missing dependencies**: `codex` (`codex` + `codex-acp`), `claude`
  (`claude-agent-acp` — plain `claude` alone is not ACP), `agy`, `pi` (`openma-pi-acp`), plus
  `revmux`, `node`, and `research_supervision_supported`.
- **Roles & recommended team**: available roles (`coordinator`, `developer`, optional `review`,
  `research`, `delivery_checks`), mixed team when multiple agents are available (owner may override
  either role) or single agent with isolated role sessions (`single_agent_isolated_sessions`).
- **Isolation & limits**: `isolation.effective_mode` reports the configured/supported **research**
  mode (`native`, using a trusted adapter profile — it is a static configuration report, never a
  live verification of adapter sandboxing, and ordinary requests never auto-invoke research); report
  host Linux process supervision from `dependencies.research_supervision_supported`. The adapter
  confirms `sandbox_option` only during ACP session setup on an actual research turn, never during
  `init`. `coordinator` and `developer` role sandbox guarantees are separate profile properties and
  must be verified independently.
- **Explicit `limitations` and `unverified` items**: clearly state that local `init` and
  `projects readiness` never verify provider login, API keys, quotas, or model availability, and
  Artel never guesses models or logins.

Ask the owner **only** for missing inputs (`missing_inputs`) and any action or parameter that the
owner has **not** already explicitly pre-approved with exact boundaries in the current instruction:

- Exact model IDs (`--coordinator-model`, `--developer-model`, optional `--research-model`) when
  creating new offline profiles — never guess them.
- Optional role overrides (`--coordinator`, `--developer`, `--coordinator-level`,
  `--developer-level`), review mode (`--review-mode coordinator|revmux`), concurrency limit
  (`--max-concurrent 1..8`), or optional native research (`--with-research` / `--research`).
- Explicit confirmation before `--apply` (and `--approve-attach` for a running daemon), unless the
  owner has already given explicit pre-approval covering that exact repository root, action,
  profiles, review mode, concurrency limit, role sandbox expectations, and research profile.

### Step 2A — Cold start (no running `arteld`)

Without a running verified `arteld`, passing live-attach flags (`--approve-attach` or
`--request-id`) blocks offline preparation: read-only preview reports
`blockers[].code == "daemon_not_running"`, and `--apply` prints an error to stderr and exits `1`
without writing config. Omit both flags during offline preparation.

After the owner confirms the choices (or when every required input and option is already explicitly
covered by the owner's pre-approved boundaries), prepare private configuration offline (including
any owner-selected non-default options such as `--review-mode revmux`, `--max-concurrent 4`, or
`--with-research`):

```sh
artelctl init --json --apply \
  --root /abs/path/to/repo \
  --coordinator codex --coordinator-model <EXACT_MODEL_ID> \
  --developer agy --developer-model <EXACT_MODEL_ID> \
  --review-mode revmux --max-concurrent 4
```

Check that the JSON reports `"status": "prepared"` and `"prepared.config_valid": true`. Record the
exact follow-up attach command emitted in `next_steps` (which pins `--expected-head <HEAD_SHA>`,
`--expected-repo-common-dir <REPO_COMMON_DIR>`, and `--expected-object-format <OBJECT_FORMAT>`)
and all owner-agreed options (`--review-mode`, `--review`, `--max-concurrent`, `--research`,
`--delivery-checks`, and profile names) so none of them are dropped after the daemon
starts. Then give the owner:

1. The manual sign-in instructions from `prepared.login_steps` (one login per private role `HOME`,
   never pasting tokens into chat).
2. If `review_mode: "revmux"` is selected, an owner-controlled preparation step to provision the
   selected `revmux` review profiles and any referenced prompt files in the revmux config directory
   before submitting work requests (never execute `revmux` during `init`).
3. If `prepared.manual_start_shell` is non-empty, the **exact manual daemon start command** from
   `prepared.manual_start_shell` to run in their own terminal (which pins a safe `/usr/bin/env PATH=...`
   wrapper around the verified `arteld` binary and `--data-dir`/`--token-file`/`--listen`/`--acp-config`
   flags). Remind the owner that `arteld` can start cleanly with zero attached projects. If
   `prepared.manual_start_shell` is empty, report the exact obstacle from `next_steps`/`limitations`
   (for example missing/blocked `arteld` or missing `/usr/bin/env`), **never** fall back to bare
   `arteld`, and require a verified external `--arteld` installation before continuing.

Do **not** start `arteld`. Wait until the owner confirms `arteld` is running, verify
`artelctl status --json` (liveness) and record only `instance_id` from `artelctl snapshot --json`
(without printing the full snapshot), then proceed to Step 2B to attach the repository.

For offline `--project` without `--root`, wait for live preview to identify the registered checkout.
Supply its verified `--root` explicitly before generating a repository-specific research policy offline.

### Step 2B — Running verified `arteld` (first or additional project without restart)

Reuse the running daemon — never restart it and never interrupt active requests in other projects.
`artelctl status --json` checks reachability only; capture and verify `instance_id` from
`artelctl snapshot --json` (saving only `instance_id`, never printing the whole snapshot) before
mutating or replaying. CLI database pinning applies within a single invocation; checking
`snapshot` between calls is non-atomic, so stop immediately if `instance_id` changes or cannot be
confirmed. Inspect available trusted named profiles if needed:

```sh
artelctl projects profiles
```

**Never drop agreed non-default parameters**: omitting `--review-mode`, `--review`,
`--max-concurrent`, `--research`, or `--delivery-checks` during live attach silently
falls back to defaults (`review_mode: "coordinator"`, `max_concurrent_requests: 1`) without error
and loses the owner's agreed policy.

1. **Re-run live read-only preview first (without `--apply`) carrying ALL agreed flags** (taken
   from Step 2A `next_steps` or the owner's explicit choices):
   ```sh
   artelctl init --json \
     --root /abs/path/to/repo \
     --coordinator <COORD_PROFILE> --developer <DEV_PROFILE> \
     --review-mode revmux --review revmux-default --max-concurrent 4
   ```
   (Include `--research`, `--delivery-checks`, and any explicit `--*-version` digests
   when selected.)
2. **Verify every evaluated field in the live preview JSON before applying**:
   - `blockers` and `missing_inputs` must both be empty.
   - `workspace.git_root` and `workspace.head_revision` match the intended repository and commit.
   - `team` matches the owner's agreed `coordinator`/`developer` profiles and their
     `profile_version` digests, `review_mode`, `review_profile` + `review_profile_version`,
     `max_concurrent_requests`, `research_profile` + version, and `delivery_checks_profile` +
     version.
   - `isolation.effective_mode` matches the agreed **research** isolation policy; verify
     `coordinator` and `developer` sandbox guarantees separately from their selected profiles (stop
     the affected project if any required sandbox condition is unconfirmed).
   - If **any** value differs from what the owner agreed (whether via confirmation reply or explicit
     pre-approved boundaries), **stop the affected project and re-confirm with the owner** before
     attaching.
3. **Before the first live attach attempt, generate and record a fresh lowercase UUID
   (`<ATTACH_UUID>`) together with all verified flags and the exact previewed Git identity
   (`--expected-head`, `--expected-repo-common-dir`, `--expected-object-format`), then run explicit
   live attach** (example with non-default `revmux` review and concurrency limit `4`):
   ```sh
   artelctl init --json --apply --approve-attach \
     --root /abs/path/to/repo \
     --expected-head <PREVIEWED_HEAD_SHA> \
     --expected-repo-common-dir <PREVIEWED_REPO_COMMON_DIR> \
     --expected-object-format <PREVIEWED_OBJECT_FORMAT> \
     --request-id <ATTACH_UUID> \
     --coordinator <COORD_PROFILE> --coordinator-version <COORD_VER> \
     --developer <DEV_PROFILE> --developer-version <DEV_VER> \
     --review-mode revmux --review revmux-default --review-version <REV_VER> \
     --max-concurrent 4
   ```
   - Saving `<ATTACH_UUID>` before the first call ensures you still have the exact idempotency key
     even if the CLI process exits abnormally or its output is lost before anything is printed.
   - Always pin `--expected-head <PREVIEWED_HEAD_SHA>`, `--expected-repo-common-dir`, and
     `--expected-object-format` copied verbatim from the live preview's `workspace` object
     (`projects profiles` only returns the daemon profile catalog, never repository identity or
     `HEAD`). If `HEAD` or repository identity changes before `--apply --approve-attach`,
     read-only preview reports a mismatch blocker (`expected_head_mismatch`,
     `expected_repo_common_dir_mismatch`, or `expected_object_format_mismatch`), while
     `--apply --approve-attach` prints an error to stderr and exits `1` with zero side effects
     (fresh UUIDs follow the same checks as CLI-generated ones). Never silently substitute a newer
     Git identity or `HEAD`: if `HEAD` or repository identity differs from an explicitly pinned
     pre-approved value or changes between live preview and `--apply --approve-attach`, stop the
     affected project, re-run read-only live preview (`artelctl init --json ...`), present the
     updated `workspace` and evaluated fields to the owner, and after fresh owner consent run the
     new attempt with a **fresh `--request-id` UUID** and the new pinned values. Note that
     `--expected-head` guards the attach check only; it does not pin the `base_revision` of future
     requests (Artel pins `base_revision` from `HEAD` at `requests create`, with optional
     `--expected-head` per request).
   - For an **existing unbound registered project**, pass `--project <PROJECT_UUID>` (omitting
     `--name` and `--description`); live `--apply --approve-attach` without `--project` or
     `--request-id` prints an error to stderr and exits `1` on an already-registered unbound
     repository.
   - Also pass `--research`/`--research-version` and `--delivery-checks`/`--delivery-checks-version`
     whenever agreed.
4. **Verify the actual returned JSON — exit `0` alone is not enough**:
   - Exit `0` with `status == "attached"`: confirm `applied: true`,
     `attachment.project.review_mode`, `attachment.binding.max_concurrent_requests`,
     `attachment.binding` profile names/versions and `canonical_root`, plus `readiness.ready == true`
     and `readiness.configured` (`review_required_for_new_requests`, `max_concurrent_requests`,
     profile refs).
   - Exit `0` with `status == "already_configured"`: `attachment` is omitted because no new attach
     mutation occurred; confirm `applied: false`, `current_project.attached == true`,
     `current_project.configured.acp_project_configured == true`, the configured profile refs under
     `current_project.configured` (`coordinator_profile`, `developer_profile`, and any active
     `review_profile`, `research_profile`, `delivery_checks_profile`), `team` (active profiles,
     `review_mode`, `max_concurrent_requests`), and `readiness.ready == true` /
     `readiness.configured`.
   - In both ready cases, still note `readiness.unverified`: provider sign-in and model availability
     are only exercised on an approved work request.
   - Exit `3`: attached/configured, full JSON printed to stdout, `readiness.ready == false` — show
     the exact failing checks and stop before creating requests.
   - Exit `1` / `2` or **lost response**: report the sanitized error from stderr. On an **unknown
     outcome** (lost response, disconnect, timeout, or HTTP 5xx), **stop**, confirm `instance_id`
     from `artelctl snapshot --json` (without printing the full snapshot) still matches the
     original database, **reconcile actual state first**
     (`artelctl projects list --root /abs/path/to/repo` and `artelctl init --json --root /abs/path/to/repo`),
     and **never replace the `--request-id`** or start a new operation. To retrieve the stored receipt, add **`--replay-only`**
     to the original `init --apply --approve-attach` command with the **original saved `--request-id <ATTACH_UUID>`**
     and **identical parameters** — including the **original `--expected-head <ORIGINAL_HEAD_SHA>`**,
     `--expected-repo-common-dir`, `--expected-object-format` (even if `HEAD` later moved), and the
     **original project selector** (keep new-project flags such as `--name`/`--description`/`--review-mode`
     instead of switching to `--project <UUID>`, or keep `--project <UUID>` if attaching an existing
     project). If the receipt is missing, stop and verify the original daemon and database. Never remove
     `--replay-only` to force recovery. Only generate a new `--request-id` after a confirmed rejection when changing parameters
     (such as a new owner-approved `HEAD`).

### Step 2C — Repeat `init` on an already-configured project

Running `artelctl init --json --root /abs/path/to/repo` again reports `"status": "already_configured"`
with the current bindings and readiness without duplicating the project or silently altering active
bindings. Never attempt to weaken `review_mode` (`revmux` → `coordinator`).

## Workflow 3 — Submit and Monitor Requests (Single or Multiple Projects)

Confirm `instance_id` from `artelctl snapshot --json` (saving only `instance_id`, never printing
the full snapshot) matches the intended database and verify readiness first
(`artelctl projects readiness --project <PROJECT_UUID>` exits `0`). On a verified Git project,
`requests create` durably pins `pinned_base_revision` from `HEAD` at creation time (and supports
optional `--expected-head <FULL_SHA>` to fail closed with `HTTP 409` if `HEAD` moved before
submission; idempotent replay returns the original pinned request without re-checking live `HEAD`).
Save a distinct lowercase idempotency key `<CREATE_UUID>`
before submitting, then use the actual `<REQUEST_UUID>` from `.id` in the response (or its
idempotent replay) for `--request` commands and owner reports:

```sh
artelctl requests create \
  --project <PROJECT_UUID> \
  --goal "<CLEAR_SCOPED_GOAL>" \
  [--expected-head <FULL_SHA>] \
  --request-id <CREATE_UUID>
```

### Read-only monitoring in CLI and TUI

Inspect live operational state without modifying anything:

```sh
artelctl requests show --request <REQUEST_UUID>
artelctl requests cards --request <REQUEST_UUID>
artelctl requests channel --request <REQUEST_UUID>
artelctl requests decisions --request <REQUEST_UUID>
artelctl requests reviews --request <REQUEST_UUID>
artelctl requests result --request <REQUEST_UUID> --format text
artelctl stats request --request <REQUEST_UUID> --format text
```

For the shared read-only terminal UI across all **active** projects (archived projects are
excluded; newly attached active projects appear automatically without restart, and closing TUI
leaves `arteld` running):

```sh
arteltui
```

Key TUI views: `arteltui` (or `artel` with no args) opens directly on the tasks Kanban board (`ViewKanbanTasks`, backed by `GET /v1/kanban/tasks` across active projects, with `f` to cycle the project filter and `Esc` to switch to overview); `Enter` on a task opens `ViewRequest` (with `d`/`в` for read-only unified diff and `o` for open decisions or blocks); `q` exits cleanly.

### Honest status reporting and owner decisions

- Always report the request's actual `state`, card states, open owner decisions, review rounds, and
  verified local revision SHA (`requests result`). Never declare a request complete while it is
  `todo`, `in_progress`, `work_blocked`, awaiting an owner decision, or missing required review.
- When an open owner decision exists (`requests decisions`), show the exact question, scope,
  verbatim options, and recommendation, and only call `artelctl requests answer` after the owner
  chooses an exact option (pre-approved project/submission boundaries never authorize answering
  runtime `requests ask` decisions on the owner's behalf):
  ```sh
  artelctl requests answer \
    --request <REQUEST_UUID> \
    --decision <DECISION_UUID> \
    --choice "<EXACT_OPTION>" \
    --request-id <ANSWER_UUID>
  ```
- To wait in an active session for one attention event on a single request without polling:
  ```sh
  artelctl requests watch --request <REQUEST_UUID> --until attention --cursor-file /private/dir/attention.json
  ```

### Submitting independent requests across multiple projects on one daemon

Use ordinary `artelctl init` / `artelctl projects attach` and `artelctl requests create` commands
to queue independent tasks across multiple projects on the same running `arteld` without
restarting the daemon or interrupting active work in other projects:

1. **Verify the single daemon, database identity, current projects, and trusted profile catalog first**:
   - First check reachability with `artelctl status --json`, capture `artelctl snapshot --json`
     locally (per Boundary 4 — never print stdout) to save only `instance_id`, and then inspect
     registered projects and trusted profiles:
     ```sh
     artelctl status --json
     artelctl projects list
     artelctl projects profiles
     ```
   - `artelctl status --json` checks reachability only. Re-check `instance_id` from a local
     capture of `artelctl snapshot --json` against that original ID before every mutating command
     and every replay (including after any pause or interruption). CLI database pinning applies
     only within a single invocation; checking `snapshot` between separate calls is non-atomic. If
     `instance_id` changes or the database cannot be confirmed, **stop** submission immediately.
     Never launch a second daemon or restart the running one.
   - Adding a new project (e.g., Project B) and submitting new ordinary requests while Project A is
     actively running leaves Project A uninterrupted. Projects that share a Git repository
     (`repo_common_dir`, including linked worktrees) share their concurrency limit automatically.
2. **Enforce exact pre-approved rights and boundaries (fail closed per project)**:
   - When the human owner has explicitly pre-approved a multi-project submission in advance (for
     example: allowed Git roots, whether attaching unattached projects is permitted, exact catalog
     profile names/versions, `review_mode`, `max_concurrent_requests`, `coordinator`/`developer`
     sandbox requirements, optional native `--research` profile, commit/HEAD rules, and per-project goals),
     proceed within those **exact** boundaries without asking redundant confirmation questions for
     parameters already approved.
   - Before mutating each project, verify independently:
     - the canonical Git root (`workspace.git_root`) is inside the owner's explicitly allowed Git
       roots (never attach or submit to an unlisted, symlink-redirected, or ambiguous checkout);
     - every selected profile exists in `artelctl projects profiles` and matches the owner's
       agreed/pre-approved profile names, version digests, `review_mode`, and
       `max_concurrent_requests` (never silently fall back to defaults or weaken `revmux` →
       `coordinator`);
     - `isolation.effective_mode` applies to **research** only (`native`) — verify
       `coordinator` and `developer` sandbox guarantees separately from their profiles/readiness
       metadata; if any required sandbox or research condition is unconfirmed, stop the
       affected project;
     - when owner consent pins a specific commit SHA, pass `--expected-head <FULL_SHA>` to
       `requests create` so the daemon verifies `HEAD` under the project lock and durably pins
       `pinned_base_revision` at creation time (failing closed `409` if `HEAD` moved before
       submission);
     - any missing input, unlisted project, or setting outside the owner's explicit consent is
       treated as unapproved.
   - **On any divergence or blocker, stop only the affected project**: if one project fails
     read-only preview/readiness, has a missing/mismatched profile, unconfirmed role sandbox or
     research isolation guarantee, unguaranteed pinned-SHA base revision, disallowed root, or any
     setting that differs from owner consent, do **not** attach or enqueue that project. Continue
     processing other independent ready projects that pass all checks, and report the exact blocker
     for each stopped project.
3. **Attach (if needed and allowed), verify readiness, deduplicate, and submit safely**:
   - Before each mutation, re-verify `instance_id` from `artelctl snapshot --json` matches the
     original saved ID (stop if it changed or cannot be confirmed).
   - If an allowed project is not yet attached and live attachment is permitted, follow Workflow 2
     Step 2B (live read-only preview first, then `artelctl init --json --apply --approve-attach`
     with a saved lowercase `--request-id <ATTACH_UUID>` and pinned `--expected-head`,
     `--expected-repo-common-dir`, `--expected-object-format`, and all agreed flags).
   - Confirm `artelctl projects readiness --project <PROJECT_UUID>` exits `0` before creating a
     request.
   - Check existing requests first (`artelctl requests list --project <PROJECT_UUID>`, following
     every page while `next_after != 0`) so already-recorded requests are never duplicated.
   - Generate and record a distinct lowercase idempotency key `--request-id <CREATE_UUID>` before
     each `artelctl requests create` call. Keep `<CREATE_UUID>` distinct from the actual
     `<REQUEST_UUID>` returned in `.id` by `requests create` (or its idempotent replay), and always
     use the returned `.id` for `--request <REQUEST_UUID>` commands and owner reports.
   - **Safe retry after a lost response, timeout, or HTTP `5xx`**: **stop**, verify `instance_id`
     from `artelctl snapshot --json` still matches the original database, reconcile state first
     (`artelctl projects list` and `artelctl requests list --project <PROJECT_UUID>`), and never
     create a new operation or fresh UUID. Replay only with the **exact original `--request-id` key
     and identical arguments** (adding `--replay-only` with the original `--expected-head`/selector
     for `init --apply --approve-attach`) to confirm or retrieve the stored receipt and `.id`.
4. **Report IDs, partial results, and the shared Kanban board**:
   - Always list every created or matched `project_id` and actual returned `request_id` (`.id`, not
     the `--request-id` idempotency key) along with its actual `state`.
   - When some projects succeeded and others stopped or failed, present a clear **partial result**
     separating queued/ready projects from stopped projects with the exact failing check or
     divergence reason (never claim full success when any project was skipped or blocked).
   - Remind the owner that all **active** attached projects (archived projects are excluded) and
     their ordinary requests appear together on the shared read-only tasks Kanban board (`arteltui`:
     `b` or `t` for tasks across active projects, `f` to cycle the project filter) without
     restarting `arteld`, and can be inspected individually with
     `artelctl requests show|cards|channel|decisions|reviews|result` using each returned
     `<REQUEST_UUID>`.

## Workflow 4 — Second-Dialogue Re-entry, Callbacks & Recovery

### Re-entering from a different dialogue (or after interruption)

1. **Verify database identity first, then read ALL recorded state — follow pagination completely
   so existing work on later pages is never missed**:
   - Before reading state, resuming, or replaying, check reachability (`artelctl status --json`)
     and confirm `instance_id` via a local capture of `artelctl snapshot --json` (per Boundary 4 —
     never print stdout) matches the original database (per-invocation pinning does not make checks
     across separate calls atomic; stop immediately if `instance_id` changed or cannot be
     confirmed).
   - Once `instance_id` is confirmed, read current state:
     ```sh
     artelctl status --json
     artelctl projects list
     artelctl requests list --project <PROJECT_UUID>
     artelctl requests show --request <REQUEST_UUID>
     ```
   - For **`callbacks list`**: `next_after` is a **numeric** cursor. Continue with
     `--after <next_after>` **only** when `has_more` is `true` and `next_after` is numerically
     greater than the previous cursor; stop immediately when `has_more` is `false` regardless of
     `next_after` (`callbacks list` echoes the input cursor in `next_after` even on an empty final
     page, so looping on nonzero `next_after` would spin forever).
   - For **`requests list`** (and other `requests` list pages such as `cards`, `channel`, `decisions`,
     `transitions`, `reviews`): continue with `--after <next_after>` while `next_after` is nonzero
     and stop when `next_after` is `0` (these responses do not use `has_more`).
2. **Inspect existing callback bindings read-only before touching callbacks**:
   ```sh
   artelctl callbacks binding --request <REQUEST_UUID>
   artelctl callbacks list --request <REQUEST_UUID>
   ```
   - Callbacks are opt-in and disabled by default.
   - If another dialogue already holds an active binding, **do not overwrite or unbind it**.
   - Switching a callback binding to the current dialogue requires explicit owner consent and CAS
     versioning (`artelctl callbacks bind --request <REQUEST_UUID> --client codex --conversation <CONV_ID> --expected-version <N>`
     or `artelctl callbacks unbind` first).
3. **Never duplicate existing work**: if a project or request already exists, continue from its
   recorded UUID and version rather than creating a second one.

### Reconciling unknown outcomes and daemon conflicts

- **Lost response / HTTP 5xx / timeout on a mutating CLI call**:
  1. **Stop** — do **not** generate a fresh `--request-id` or create a new operation.
  2. Verify `instance_id` from `artelctl snapshot --json` (without printing the full snapshot)
     still matches the original database; if it changed or cannot be confirmed, stop and verify
     the daemon/database before any retry.
  3. Read current state (`projects list`, `requests list`/`show`, `callbacks show`) to see whether
     the mutation committed.
  4. Replay with the **exact original `--request-id <UUID>` and identical payload** to retrieve the
     stored receipt (and for `requests create`, the server-assigned `.id`) without duplicating work
     (for `artelctl init --apply --approve-attach`, add `--replay-only` and preserve the original
     `--expected-head <ORIGINAL_HEAD_SHA>` and the original project selector — `--name`/new-project
     flags vs `--project <UUID>` — even if `HEAD` has since moved).
- **Unknown callback or notification (`state: "unknown"` / `daemon_restart`)**:
  1. Confirm the previous `callbacks receive` or `notifications receive` process has exited.
  2. Verify whether the target dialogue or `agterm` session actually received the message.
  3. Only then run `callbacks resolve` or `notifications resolve` with `--expected-version <N>`.
- **Blocked ACP turn or worktree mismatch (`work_blocked`)**:
  1. Inspect `requests show`, `requests cards`, `requests channel`, `requests reviews`, and local
     Git state in the recorded worktree path.
  2. Confirm whether any commit or external effect already happened before sending an owner unblock
     message via `artelctl requests message --request <UUID> --recipient <PARTICIPANT> --text "..."`.
- **Single-daemon lock, stale discovery, or version conflict**:
  - `arteld` keeps `/tmp/artel-owner-<UID>` (owner lock + `instance.json`) and `<data-dir>/daemon.lock`.
  - Clients verify the daemon certificate fingerprint, database UUID, and discovery protocol version
    before sending any credential.
  - Never bypass discovery or send credentials to an unverified listener. If discovery is stale or
    reports an older/conflicting daemon, ask the human owner to inspect the running process, stop it
    cleanly if upgrading, preserve its data/token paths, and start one updated `arteld` manually.

## References

- Repository entry point: [README.md](../../README.md)
- Detailed CLI, upgrade, `init`, and recovery guide: [docs/development.md](../../docs/development.md)
- Read-only terminal UI (`arteltui`): [docs/tui.md](../../docs/tui.md)
- Validated HTTP OpenAPI 3.0.3 contract: [api/openapi.yaml](../../api/openapi.yaml)
