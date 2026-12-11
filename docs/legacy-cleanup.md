# Historical cleanup of the Artel bot

This inventory records the replacement of the bot by Artel v2. Paths and validation results below refer to that transition. The [development guide](development.md) describes the current service.

## Explicit tracked removal inventory

The following complete tracked subtrees belong exclusively to the old bot:

- `cmd/agent/` — bot entrypoint
- `internal/` — old agent, providers, storage, tools, transports and tests (replaced with v2 packages)
- `configs/` — bot example configurations and ignore rules
- `scripts/` — bot management/check scripts (replaced with v2 checks)
- `tests/e2e/` — bot-specific fixtures, reports and shell tests
- `docs/roles/` — old bot role definitions

Individual removed files:

- `config.example.yaml`
- `Dockerfile`, `docker-compose.yml`, `docker-compose.bots.yml`, `.dockerignore`
- `.github/workflows/docker-publish.yml`
- `DEPLOY.md`, `USER_GUIDE.md`
- `docs/backlog.md`, `docs/e2e-testing.md`, `docs/headless-setup.md`, `docs/multi-instance-guide.md`

README, Makefile, lint configuration and agent instructions are replaced, not retained as active bot instructions. Historical bot plans in `docs/plans/completed/` are not current instructions; that directory also holds the completed v2 foundation contract and validation records. All architecture, experiment and current plan files are preserved unchanged by cleanup.

## Local data inspection

Before removal, existence checks (including dangling symlinks) found none of:
`data/`, `config.yaml`, `.env`, `configs/analyst-bot.yaml`,
`configs/developer-bot.yaml`, `configs/tester-bot.yaml`.
Their deletion is a no-op. No credential contents were read and no symlinks followed.
No external installation, Docker volume, host service, shared Pi/SSH directory or other project was modified.

## Final state and validation

The v2 foundation replaced the bot implementations in `internal/`, `scripts/` and `tests/e2e/`. Its checks covered Go, Qt, API, race detection, restart and concurrency. The disposable Arch package was validated locally. The [foundation validation records](plans/completed/20261117-artel-v2-foundation-desktop.md) describe that revision. The cleanup covered the repository only.
