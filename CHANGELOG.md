# Changelog

## Unreleased

### Changed

- Epic research now runs exclusively through a trusted adapter's native sandbox (`mode: "native"` or omitted `mode` with `trusted_adapter: true`, dedicated `profile`, `sandbox_option`, and `policy_file`) with Linux process supervision, detached worktree verification, and post-turn Git checks.
- Linux CI and `scripts/pre-mr` run the full Go package suite (including `internal/acp` and `internal/app`) in both normal and `-race` modes directly on Linux without booting research VMs.

### Removed

- Removed Landlock/seccomp OS-level research isolation (`mode: "landlock"`), `--isolation` from `artelctl init`, and both research VM runners (`scripts/research-vm*` and `.github/ci/research-vm*`).

### Upgrading from 0.2.0

- Existing `native` research configurations (explicit `"mode": "native"` or omitted `"mode"` with a valid native profile) keep the same profile digest and continue working without reconfiguration.
- Historical completed or failed research records in SQLite remain readable. Any previously queued `landlock` or pre-v31 empty-binding research attempt that reaches claim is failed closed (`research_policy_changed`) before adapter launch so it never runs under a different policy and does not stall other queued work; if startup reconciliation runs first for an unresolved project binding or a daemon started without `--acp-config`, those queued attempts finish as `failed` with `coordinator_profile_not_configured` or `acp_not_configured` (also without launching an adapter).
- Static `--acp-config` projects that explicitly set `"mode": "landlock"` (inline under `projects.<id>.research`) or reference a retired `landlock` entry from `research_profiles` via `projects.<id>.research_profile` now fail config loading with an actionable error: remove retired `landlock` entries from `research_profiles`, remove or update static `research` / `research_profile` fields to a trusted `native` research profile (`trusted_adapter: true`, dedicated private `profile`, `sandbox_option`, and `policy_file`), or omit research to continue ordinary development and manual `epic-goals propose`.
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
