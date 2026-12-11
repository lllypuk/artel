# Artel v3

Local project/task service with a Go 1.27.5 API, CLI and SQLite. The bot product is retired; no Telegram, Mattermost, LLM or Docker dependency. Pi/Node are optional only for an explicitly loaded observer; daemon and CLI remain independent.

## Product stage and audience

Artel is being built from scratch for a private pilot. It currently has no users. The project owner will be its first user. Existing code, fixtures and historical schemas do not establish a deployed user base. Assess compatibility work against actual usage and the current task. Wait for the owner’s explicit go-ahead before demonstrating Artel to anyone else, publishing it, or inviting additional users.

## Quality gates

After every code change run `make lint test`. Before completing each plan task run its additional gates, initially `make lint test build`. Final acceptance uses `make check` and, on Arch, `make package-check`; see `docs/development.md` for isolated CLI examples and delivery boundaries. Never commit failing lint/tests or disable checks to pass. Use golangci-lint 2.16.0; `GOLANGCI_LINT` can point to a private installation. No automatic host package installation.

## Boundaries

- The stable implemented contract, validation gates and isolated examples are in `docs/development.md`. Follow the current approved task; do not rerun completed plans. Architecture/experiment documents describe wider future scope, not permission to implement it.
- Autonomous agents, including Codex, agy and Pi, use the same ACP execution path in the application core for both coordinator and developer roles. Adapter-specific commands, models and options belong in the project profile. Preserve manual Pi observation and explicit delivery as a separate opt-in mode.
- `arteld` owns SQLite. The CLI uses HTTP.
- Manual state changes do not run agents, verify MRs or deploy anything. Opt-in Pi observation is telemetry only, never delivery, writer assignment or task completion. Keep observer auth/store/polling/mutations separate from owner manual state/drafts; do not collect dialogue/tool payloads. Do not add slash commands or bot tools. The separate opt-in delivery mode (stage 4a) sends one owner's task message to the explicitly bound Pi session only after `artelctl delivery enable`; it never auto-resends unknown outcomes, never prompts busy sessions and never activates from observer config alone.
- Preserve Git history, architecture, experiments and historical completed plans. Cleanup inventory: `docs/legacy-cleanup.md`.
- Tests use temporary paths, private HOME and ephemeral ports; never production data/services or real credentials. Do not change desktop settings.
- No main push, merge, deployment, package installation or service activation. No global Pi/agterm/Omarchy changes; standalone observer artifact is explicitly loaded, never auto-discovered.

## Layout

`cmd/arteld`, `cmd/artelctl`, `internal/api`, `internal/domain`, `internal/store`, `internal/app`, `scripts`. The daemon owns `artel.sqlite` under its private locked data directory; domain mutations run in immediate transactions with events/receipts. HTTP exposes authenticated domain CRUD, snapshot/history and replayable SSE alongside public `/healthz`.
