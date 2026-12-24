# Changelog

## Unreleased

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
