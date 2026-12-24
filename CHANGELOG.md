# Changelog

## Unreleased

### Changed

- Artel now operates on a request-first `Request → tasks (RequestCard)` workflow without parent epic entities. Independent `Request → RequestCard` execution, versioned request plans (`save-plan`), selective consultation, `DeliveryGroup` (`delivery_goal_id`, `artelctl delivery-groups verify`), `artelctl init` and live `projects attach` (`project_acp_bindings`), the preserved native research executor (`internal/app/research.go`, not auto-invoked by requests), and opt-in manual Pi observation/delivery all remain supported.
- `arteltui` opens the live downstream tasks Kanban board directly (`b` or `t` from the overview, backed by `GET /v1/kanban/tasks` with `project_id` filtering only) alongside on-demand active workspace files and request reports.
- Native research runs exclusively through a trusted adapter's native sandbox (`mode: "native"` or omitted `mode` with `trusted_adapter: true`, dedicated `profile`, `sandbox_option`, and `policy_file`) with Linux process supervision, detached worktree verification, and post-turn Git checks.
- Linux CI and `scripts/pre-mr` run the full Go package suite (including `internal/acp` and `internal/app`) in both normal and `-race` modes directly on Linux without booting research VMs.

### Removed

- Removed epics and all epic CLI, HTTP, Kanban, and queue surfaces: `artelctl epic-goals`, `artelctl requests epic-channel|epic-publish|epic-ack`, `--epic-key`, `--expected-epic-version`, `/acp/v1/projects/{project}/epic-goals*`, `/acp/v1/requests/{request}/epic-channel*`, `/v1/kanban/goals`, the `goal_id` query filter on `/v1/kanban/tasks`, and the epic research queue (`epic_research_attempts` scheduling).
- Removed Landlock/seccomp OS-level research isolation (`mode: "landlock"`), `--isolation` from `artelctl init`, and both research VM runners (`scripts/research-vm*` and `.github/ci/research-vm*`).

### Upgrading from 0.2.0

- **SQLite schema v35 fail-closed gate (fresh database recommended for pilot DBs with epic data):** Opening or upgrading a database enforces a strict fail-closed compatibility gate (`ErrIncompatibleLegacyEpicData`) inside the migration transaction and on every v35 startup before recovery or scheduling. Any database containing `epic_goal_requests`, `epic_research_attempts`, `background_operations.kind='epic_research'`, `epic_work`, `epic_goal_version`, dangling `approved_goal_*`/`submitted_goal_*` references, `$.requests` in goal snapshots, pre-existing `legacy_request_epic_keys` before v35, or damaged/view-substituted schema is rejected without modifying or recreating the database. If upgrading from a pilot database that used epic goals or epic research, stop the old daemon, back up its `--data-dir` and `--token-file`, and start from a fresh database. Clean or eligible unlinked v34 databases upgrade cleanly to v35, archive any unlinked `(request_id, project_id, epic_key)` values once into `legacy_request_epic_keys`, and preserve byte-exact legacy `WorkRequestReceipt` replay.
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
