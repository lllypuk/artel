# Artel v3

Local request and task service with a Go 1.27.5 daemon, CLI, TUI and SQLite. All binaries build purely in Go with zero Pi or Node dependencies. ACP role profiles select separately installed agent adapters.

## Product stage and audience

Artel is being built from scratch for a private pilot. It currently has no users. The project owner will be its first user. Existing code, fixtures and historical schemas do not establish a deployed user base. Assess compatibility work against actual usage and the current task. Wait for the owner’s explicit go-ahead before demonstrating Artel to anyone else, publishing it, or inviting additional users.

## Changelog

For each user-visible change, update [CHANGELOG.md](CHANGELOG.md) under `Unreleased` in the same MR. Describe the effect on users and any required upgrade steps. At release, move those entries under the version from the tag and the actual release date (`YYYY-MM-DD`), link the release and start a fresh `Unreleased` section. Preserve previous releases.

## Quality gates

After every code change run `make lint test`. Before completing each plan task run its additional gates, initially `make lint test build`. Final acceptance uses `make check`. See `docs/development.md` for isolated CLI examples and delivery boundaries. Never commit failing lint/tests or disable checks to pass. Use golangci-lint 2.16.0; `GOLANGCI_LINT` can point to a private installation. No automatic host package installation.

Before opening a GitLab MR, run `bash scripts/pre-mr <main-ref-or-sha>` on the clean commit to be submitted, using the intended main base. This includes `go mod verify` and `make check`. The lightweight GitLab job checks formatting, Python and selected offline Go tests. See [the pre-MR command](docs/development.md#local-verification-before-a-gitlab-mr).

## Choosing tests

- Before adding a test, name the failure the owner or a calling agent would observe and explain how it could pass the existing checks. If an existing test already detects it, adding none is a valid outcome.
- Exercise the least expensive boundary that can expose the failure. A store test can show a ready request being starved. Losing or repeating a submitted revision across a daemon crash calls for a real process and durable state. Extend a nearby test when it can demonstrate the same failure clearly.
- Protect machine-readable CLI output, exit codes, credential scope and durable receipts where callers rely on them. Wording, internal call order and literal lines in configuration need a concrete consumer before they warrant an assertion.
- Before removing a check, identify the surviving test and what it observes, or explain why the assertion protects no current contract. When coverage overlaps across layers and the equivalence is uncertain, make a small reversible fault in an isolated checkout and confirm the surviving test fails for the expected reason. Judge a cleanup by the risks still covered and the measured cost of running it.

## Boundaries

- The stable implemented contract, validation gates and isolated examples are in `docs/development.md`. Follow the current approved task; do not rerun completed plans. The current architecture is in `docs/architecture/README.md`. Archived proposals and experiment reports provide historical context.
- Autonomous agents, including Codex, agy and Pi, use the same ACP execution path in the application core for both coordinator and developer roles (`execution_mode: direct | coordinator`). Adapter-specific commands, models and options belong in the project profile.
- `arteld` owns SQLite. The CLI (`artel`, `artelctl`) and TUI (`arteltui`) use HTTP.
- Manual state changes do not run agents, verify MRs or deploy anything. Keep existing SQLite databases readable without destructive `DROP TABLE` migrations on historical tables (`tasks`, `observers`, `delivery_bindings`, `merge_train_*`, `delivery_groups_*`, etc.).
- Preserve Git history, v3 architecture, v3 experiments and completed v3 plans.
- Tests use temporary paths, private HOME and ephemeral ports; never production data/services or real credentials. Do not change desktop settings.
- Ordinary pushes, including to `main`, are allowed to Sasha’s own GitLab and GitHub repositories. Verify the destination and follow the parent directory’s approval rules and all required checks. This permission does not cover force-pushes.
- No deployment, package installation or service activation. No global Pi/agterm/Omarchy changes.

## Layout

`cmd/arteld`, `cmd/artelctl`, `cmd/arteltui`, `cmd/artel`, `internal/api`, `internal/domain`, `internal/store`, `internal/app`, `internal/tui`, `internal/acp`, `internal/worktree`, `scripts`. The daemon owns `artel.sqlite` under its private locked data directory; domain mutations run in immediate transactions with events/receipts. HTTP exposes authenticated project/request/Kanban/stats/flow APIs and replayable ACP SSE alongside public `/healthz`.
