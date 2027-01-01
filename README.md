# Artel

Artel is a local Go service with SQLite, an owner CLI (`artel` and `artelctl`), and a terminal UI (`arteltui`). Codex, Claude Code, agy and Pi can take either role through the same ACP executor. With project ACP profiles enabled, `arteld` runs autonomous `Request → tasks (RequestCard) → immutable results (CardResult)` work in `direct` (deterministic Go orchestrator without an LLM coordinator) or `coordinator` mode without parent epics, continuing after the submitting CLI exits. New `coordinator` requests default to `task_result_v1` (isolated per-task Git branches/worktrees or non-Git verified artifacts, per-card mandatory `revmux` review budgets/continuations/pauses, per-card checks and MR publication boundaries, and aggregated `Request.task_progress`, while `direct` requests and explicit `--protocol review_flow_v1` / existing requests keep `review_flow_v1`), support bounded owner continuation/pause (`review-budget`/`review-continue`/`review-pause`), pre-close required acceptance checks (`requests checks|run-checks|waive-check`), iterative technical operations (`requests tech-ops`), follow-up continuations from verified revisions (`requests follow-up|chain`), separated progress summaries, scoped stdio MCP access (`artelctl mcp`), and live multi-project observation in `artel` / `arteltui` (`/v1/kanban/tasks`, read-only by default, explicit `--write`). [Configure ACP and submit a request](docs/development.md#autonomous-requests-through-acp).

See the [changelog](CHANGELOG.md) for release notes, upcoming changes and upgrade instructions.

## Build and checks

Use Go 1.27.5, golangci-lint 2.16.0, make and Python 3. All binaries (`arteld`, `artelctl`, `arteltui`, `artel`) build purely in Go with zero Pi or Node dependencies. With a newer Go installation, set `GOTOOLCHAIN=go1.27.5`. Set `GOLANGCI_LINT` to the pinned binary if needed.

```sh
make build                         # standalone daemon, CLIs, and TUI
make check
```

For end-user or agent-driven installation, setup, upgrade, and rollback without `sudo` (installing `artel`, `arteld`, `artelctl`, `arteltui` into `~/.local/bin` with mandatory `SHA256SUMS` verification, automatic backups, optional `--skill-dir`, and opt-in owner-approved `--restart`), use [install.sh](install.sh) together with [skills/artel/SKILL.md](skills/artel/SKILL.md):

```sh
./install.sh status --check-latest --json
./install.sh install --json
./install.sh setup -- --json --root /abs/path/to/repo
./install.sh upgrade --json
```

Run `./build/bin/arteld` in the foreground on the laptop or VM. Use `./build/bin/artel` or `./build/bin/artelctl` from a second shell on the same host.

```sh
./build/bin/arteld
./build/bin/artelctl status --json
./build/bin/artelctl snapshot --json
```

The daemon defaults to `${XDG_DATA_HOME:-$HOME/.local/share}/artel/v2` and `${XDG_CONFIG_HOME:-$HOME/.config}/artel/local-owner.token`. First startup creates a 32-byte random owner secret (64 hex characters plus newline), never replaces an existing credential, and refuses unsafe ownership/permissions or symlinks. Private directories must be 0700 and the token file 0600; existing permissions are not silently repaired. Do not print or copy the token into command arguments, URLs or logs.

A normal build runs one daemon per OS user. Use the [isolated CLI example](docs/development.md#isolated-cli-example) for a disposable instance with a private lock scope. The CLI discovers the local daemon and verifies its TLS identity before sending credentials. It supports `status|snapshot --json --endpoint https://127.0.0.1:PORT --token-file PATH`, read-only/explicit `init` ([guided setup with `artelctl init`](docs/development.md#guided-setup-and-attachment-with-artelctl-init)), and owner-only `projects profiles|attach|update-binding|register|list|readiness|preflight|smoke|worktrees` for onboarding, live binding updates, non-executing dependency/tool preflight, and confirmed merged-worktree cleanup ([first-run project setup](docs/development.md#register-the-project-and-prepare-profiles)); status reads public liveness, snapshot and projects read the private credential internally. A portable operator skill for Codex, Claude Code, agy, and Pi lives in [skills/artel/SKILL.md](skills/artel/SKILL.md) (note that published `v0.1.0` does not include `artelctl init`). Requests have bounded timeouts, no proxies/redirects, and nonzero exits on failures. Browser Origin requests and mismatched Host headers are rejected. The validated domain contract is in [api/openapi.yaml](api/openapi.yaml).

SQLite uses WAL, foreign keys, FULL synchronous commits and a persistent database instance UUID (schema v51); incompatible databases fail startup without recreation, and historical tables remain non-destructively readable without `DROP TABLE` migrations. Schema v35 enforces a strict fail-closed compatibility gate (`ErrIncompatibleLegacyEpicData`) for pre-v35 legacy epic data, followed by in-place migrations through v51 (`review_flow_v1`, `flow_units`, ACP handoff recovery, pre-close acceptance checks with FK-safe `block_reactions` rebuild, follow-up continuations/worktree cleanup with FK-safe `request_workspaces` rebuild, optional `Request` plan approval, historical merge-train queue tables, v43 Closed-Loop Foundation tables, v44 `request_tech_ops`, `work_requests.execution_mode`, and FK-safe optional coordinator bindings in `project_acp_bindings`, v45 `request_numbers`, `work_requests.closed_at`, and `request_block_resolutions`, v46 unified monotonic request/card short numbering in `request_numbers` with a one-time projection backfill of existing rows without rewriting historical request or card payloads, v47 `request_event_deliveries` for per-consumer initiator event delivery confirmation, v48 `request_review_grants` for explicit bounded owner-audited review continuations, v49 `request_review_pauses` plus `review_candidate_ready` events, v50 `task_result_v1` per-card workspaces, immutable `card_results`, per-card reviews/grants/pauses/checks/deliveries, `projects.workspace_mode`, and FK-safe `request_events`/`flow_units` rebuild, and v51 `card_review_repeat_stops` for explicit `review_policy=mvp` per-card repeat-cause auto-stops). Do not point the daemon at a legacy bot database.

Mutations require a UUID `Idempotency-Key`; edits/transitions require expected versions. Retry uncertain outcomes with the same key/payload. `GET /v1/snapshot` returns `{instance_id, event_seq, projects}` (snapshots exceeding 32 MiB fail with 413, never partial data). Request events replay via `GET /acp/v1/events` and stream via `/acp/v1/stream` (`instance_id` and `after` cursor; wrong-instance/future cursors return `409 reset_required` before streaming). The OpenAPI 3.0.3 document is checked using the pinned Go kin-openapi validator (no downloaded CLI validator).

Start with the [product](PRODUCT.md) and [documentation index](docs/README.md). The [development guide](docs/development.md) covers running autonomous requests, CLI/TUI workflows, and quality gates. The [roadmap](docs/roadmap.md) tracks upcoming work and remaining live pilots.
