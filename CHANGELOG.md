# Changelog

## Unreleased

### Added

- **Offline check-order comparison protocol and analyzer (`scripts/check_order.py`):**
  - Pure-Python standard-library CLI (`stamp` / `report`) for comparing parallel vs post-review `scripts/pre-mr` runs without invoking Git, `revmux`, daemons, or network services.
  - Verifies `revmux` JSON scope/window/sources and `pre-mr` HEAD/base/pass log markers, computes de-overlapped post-rejection directory blocking (`[verdict, editable)`), reaction latency (`< 60s` without rounding), delivery evidence before merge, protocol compliance, three-pair lead-time medians, repeat costs, and 7-day quality coverage with non-erasable stop signals (`delivery_permission_granted: false`).
  - Documented A/B pilot protocol and standalone synthetic fixture in `docs/experiments/agent-efficiency/check-order/README.md` (live six-task pilot remains a separate owner-approved step).
- **Flow units, delivery boundaries, wait tracking, and TUI «Поток» (schema v37):**
  - `artelctl requests create` creates an independent `flow_unit` (`flow_unit_id` returned on `WorkRequest`, separate from `delivery_goal_id`) with immutable boundary `local_acceptance` (default; delivered atomically on `close`) or `target_branch` (`--flow-target <branch>`), immutable project IANA timezone (`--flow-timezone`, default `UTC`), and explicit attempt continuation via `--flow-previous-request UUID` after a terminal attempt (`done` awaiting branch or `closed_external`). First successful `start` records commitment once without resetting on follow-up attempts.
  - Owner-only `artelctl flow confirm`, `flow cancel` (accounting-only, leaving open request execution/blocks unchanged), `flow check-start`, and `flow check-finish` (`POST /v1/flow/{unit}/confirm|cancel|checks|checks/{check}/finish`) record explicit delivery attestations, accounting cancellations, and external check attempts (`pre_mr`, `ci`, `other`) without invoking Git or external commands.
  - Optional `--responder-kind human|initiator_agent|unknown` on owner `requests answer` and `requests message` distinguishes declared human vs initiator-agent wait resolution without inferring human participation from owner credentials alone.
  - `artelctl stats flow --project UUID` (`GET /v1/stats/projects/{project}/flow`) returns single-snapshot throughput, lead time distributions by boundary, WIP/age, de-overlapped waits and active-ACP overlap, two-denominator autonomy and external-assisted shares, DST-safe calendar series (`day`/`week`), cursor-paginated lists (`--list`, `--after`, `--limit`), and single-unit histories (`--unit`) pinned to `--snapshot` (`HTTP 409 stale_snapshot` on concurrent updates).
  - Read-only `arteltui` adds the «Поток» screen (`f` / `а` from overview) for project/bucket switching, compact series and CFD view, list pagination, unit history, and jump to existing request reports with `Esc` restoring filters and selection.
- New autonomous requests now run under `protocol_version: "review_flow_v1"` (set automatically by `arteld` on request creation) with explicit in-stage review actions via `artelctl requests move --review-action accept|rework|resubmit` (`POST /acp/v1/requests/{request}/cards/{card}/transition`) and structured `CardTransition.action` markers (`start`, `submit`, `stage_advance`, `accept`, `rework`, `resubmit`, `dependency_invalidated`, `approve_consultation`, `close_done`).
- `artelctl requests cards`, `artelctl requests card`, and `artelctl requests transitions` now accept `--format json|text` (default `json`) to display card review status, round, intermediate acceptance, pinned dependencies, and structured transition actions.

### Changed

- **In-stage review, intermediate card acceptance, and atomic `done` on `close` (`review_flow_v1`):**
  - After initial submission (`development → review`), cards stay in their post-submission stage (`review`, `testing`, `pull_request`, `release`) during review fixes. Manual moves to `done` and rollbacks from `review` to `development` are rejected in `review_flow_v1`.
  - Coordinator `--review-action accept` records intermediate acceptance for the presented revision and accepted direct dependencies (`review_status: "accepted"`, `acceptance` populated), unblocking dependent cards and request-level `request-review`/`close` without marking the card `done`.
  - Coordinator `--review-action rework` (without `--revision`) clears the submission and acceptance inside the same stage (`review_status: "rework_requested"`), wakes the developer for `--review-action resubmit`, and transitively invalidates affected dependents (`review_status: "reverify_required"`, `action: "dependency_invalidated"`) while preserving their presented SHA for explicit re-acceptance or rework without touching independent branches.
  - `request-review` and `close` require every card in a `review_flow_v1` request to hold valid intermediate acceptance (with no active block). Successful `close` records the pre-close verified `card_id + version + revision` snapshot in `RequestResult.cards`, then in the same transaction advances all cards to `done` (`action: "close_done"`) and emits one `card_done` event per card before `request_completed`. No `card_done` events are emitted before `close`, and `close-external` does not mark cards `done`.
- **Kanban, TUI, and metrics alignment:** Read-only Kanban (`GET /v1/kanban/tasks` and `arteltui`) shows card review status (`pending_review`, `rework_requested`, `accepted`, `reverify_required`), review round, responsible role/actor distinct from observed 3A ACP activity, card revision SHA separately from integrated `revmux` review SHA, dependency waits, and fail-closed `unknown_protocol` warnings. Card history and «Приёмка и помощь» render structured `CardTransition.action` markers, distinguish `testing`/`pull_request`/`release` rework from legacy `done → development` reopens, and handle pre-close `Result.cards` versions cleanly alongside post-close final card versions. `artelctl stats` counts `review_flow_v1` submissions (`submit`/`resubmit`), returns (`rework` from `review` or post-submission stages), continuous stage durations without resetting age on in-stage actions, and revocable intermediate dependency availability intervals while preserving legacy calculations.
- Artel now operates on a request-first `Request → tasks (RequestCard)` workflow without parent epic entities. Independent `Request → RequestCard` execution, versioned request plans (`save-plan`), selective consultation, `DeliveryGroup` (`delivery_goal_id`, `artelctl delivery-groups verify`), `artelctl init` and live `projects attach` (`project_acp_bindings`), the preserved native research executor (`internal/app/research.go`, not auto-invoked by requests), and opt-in manual Pi observation/delivery all remain supported.
- `arteltui` opens the live downstream tasks Kanban board directly (`b` or `t` from the overview, backed by `GET /v1/kanban/tasks` with `project_id` filtering only) alongside on-demand active workspace files and request reports.
- Native research runs exclusively through a trusted adapter's native sandbox (`mode: "native"` or omitted `mode` with `trusted_adapter: true`, dedicated `profile`, `sandbox_option`, and `policy_file`) with Linux process supervision, detached worktree verification, and post-turn Git checks.
- Linux CI and `scripts/pre-mr` run the full Go package suite (including `internal/acp` and `internal/app`) in both normal and `-race` modes directly on Linux without booting research VMs.

### Fixed

- A direct message to a developer no longer prevents the coordinator from rechecking a dependent card or finishing the request after the reply. Rechecks that become ready during a block are retained until owner recovery.
- In `review_flow_v1`, autonomous closure waits for directed developer turns. Even manual closure cannot interrupt a developer during ACP setup or execution. Manual-only workflows do not require ACP to consume messages.
- Open requests on an unsupported protocol no longer restrict concurrency on a neighboring project's repository after their project moves.
- Queue metrics no longer count rework time as coordinator wait when an acceptance is withdrawn before the turn ends, or developer recovery time when the final card was accepted during a block.
- If a coordinator revokes an acceptance before its turn is interrupted, recovery now requires owner intervention unless a valid completed handoff from that turn remains.
- `artelctl stats` no longer lists assignments as ready while a request review is pending or running. After review, queue time excludes the review interval, including for participants who received a direct message.

### Removed

- Removed epics and all epic CLI, HTTP, Kanban, and queue surfaces: `artelctl epic-goals`, `artelctl requests epic-channel|epic-publish|epic-ack`, `--epic-key`, `--expected-epic-version`, `/acp/v1/projects/{project}/epic-goals*`, `/acp/v1/requests/{request}/epic-channel*`, `/v1/kanban/goals`, the `goal_id` query filter on `/v1/kanban/tasks`, and the epic research queue (`epic_research_attempts` scheduling).
- Removed Landlock/seccomp OS-level research isolation (`mode: "landlock"`), `--isolation` from `artelctl init`, and both research VM runners (`scripts/research-vm*` and `.github/ci/research-vm*`).

### Upgrading from 0.2.0

- **SQLite schema v37 additive flow tables (clean start optional; no historical backfill):** `arteld` advances `PRAGMA user_version` to **37** after v36 by adding four empty tables (`flow_project_calendars`, `flow_units`, `flow_attempts`, `flow_checks`) without rewriting or backfilling pre-v37 requests (historical unlinked requests keep working normally and appear separately under `unlinked_requests`). Pre-v37 binaries fail closed on v37 databases. For a fresh pilot database, stop the old daemon, back up `--data-dir` and `--token-file`, and start `arteld` in a new private data directory.
- **SQLite schema v36 fail-closed barrier (no DB reset for clean v35 databases):** After the v35 legacy-epic compatibility gate passes, `arteld` advances `PRAGMA user_version` to **36** inside the shared migration transaction without adding tables, resetting clean v35 databases, or rewriting existing records. Pre-v36 binaries fail closed on v36 databases before recovery or scheduling. Rollback to pre-v36 binaries requires restoring a pre-upgrade backup of `--data-dir` (and `--token-file`) alongside the matching older binaries. Pre-v0.3.0 requests (with `protocol_version` omitted) keep their original stage-only workflow, ACP instructions, transitions, results, and receipts intact; requests carrying an unknown `protocol_version` are rejected fail-closed for writes and scheduling without blocking neighboring requests.
- **SQLite schema v35 fail-closed gate (fresh database recommended for pilot DBs with epic data):** Opening or upgrading a database enforces a strict fail-closed compatibility gate (`ErrIncompatibleLegacyEpicData`) inside the migration transaction and on every v35 startup before recovery or scheduling. Any database containing `epic_goal_requests`, `epic_research_attempts`, `background_operations.kind='epic_research'`, `epic_work`, `epic_goal_version`, dangling `approved_goal_*`/`submitted_goal_*` references, `$.requests` in goal snapshots, pre-existing `legacy_request_epic_keys` before v35, or damaged/view-substituted schema is rejected without modifying or recreating the database. If upgrading from a pilot database that used epic goals or epic research, stop the old daemon, back up its `--data-dir` and `--token-file`, and start from a fresh database. Clean or eligible unlinked v34 databases upgrade cleanly to v35 (and then v36), archive any unlinked `(request_id, project_id, epic_key)` values once into `legacy_request_epic_keys`, and preserve byte-exact legacy `WorkRequestReceipt` replay.
- Existing `native` research configurations (explicit `"mode": "native"` or omitted `"mode"` with a valid native profile) keep the same profile digest and remain accepted by config loading (research is not auto-invoked by ordinary requests).
- Static `--acp-config` projects that explicitly set `"mode": "landlock"` (inline under `projects.<id>.research`) or reference a retired `landlock` entry from `research_profiles` via `projects.<id>.research_profile` fail config loading with an actionable error: remove retired `landlock` entries from `research_profiles`, remove or update static `research` / `research_profile` fields to a trusted `native` research profile (`trusted_adapter: true`, dedicated private `profile`, `sandbox_option`, and `policy_file`), or omit research to continue ordinary development.
- Projects previously attached via `artelctl projects attach` to a catalog `landlock` research profile cannot be silently rebound in place: after removing the `landlock` entry from `research_profiles` in `--acp-config`, Artel preserves the stored project data and reports a binding issue for that project while sibling projects with valid bindings continue running. Do not edit SQLite directly or substitute another profile under the same catalog name (which produces a profile version mismatch).

## [0.2.0](https://github.com/lllypuk/artel/releases/tag/v0.2.0) - 2026-12-24

### Added

- Use [`artelctl init`](docs/development.md#guided-setup-and-attachment-with-artelctl-init) or the [Artel skill](skills/artel/SKILL.md) to discover installed agents, preview a team and configure a project. Setup leaves daemon startup to the owner and makes no model calls.
- Attach projects to a running daemon with `artelctl projects attach`. Work in other projects can continue while you add a project.
- Queue independent ordinary requests across multiple projects on one daemon using `artelctl requests create` and the [Artel skill](skills/artel/SKILL.md), and follow all projects together on the shared read-only `arteltui` Kanban board.

### Changed

- New agy profiles created by `artelctl init` request Auto mode inside the sandbox. The daemon checks that agy accepted it before sending work.
- On Linux, Artel runs one daemon per user. Local clients verify the daemon and the selected data directory before sending owner credentials.
- Projects sharing a Git repository now share its concurrency limit across agent turns and reviews.

### Fixed

- On Git 2.43, Artel can verify a linked worktree for review while holding locks on both HEAD and the assigned branch.
- Research checks that Artel can supervise child processes before accepting work in either isolation mode.
- ACP readiness checks catch missing executables and scripts before a role starts, including supported Node, `env` and `CODEX_PATH` launch configurations.

### Upgrading from 0.1.0

Stop the old daemon and back up its data and credentials. Upgrade `arteld`, `artelctl`, `arteltui` and the CLI used by ACP profiles together. Keep the original paths and [verify the upgraded installation](docs/development.md#single-local-daemon-and-upgrades).

## [0.1.0](https://github.com/lllypuk/artel/releases/tag/v0.1.0) - 2026-12-21

### Added

- Run local development requests with an ACP coordinator and developers. Work continues when the submitting terminal closes.
- Research an epic, request revisions and approve a plan before dependent work begins.
- Follow goals and tasks on read-only terminal boards. Inspect the latest confirmed agent activity, waiting reasons and changed paths for the selected request.
- Inspect review results and verified local Git revisions through the owner CLI. Individual task completion leaves epic-wide acceptance to the owner.
