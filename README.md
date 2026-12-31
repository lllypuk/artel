# Artel

Artel is a local Go service with SQLite and an owner CLI. The owner manages projects, manual tasks (`domain.Task`) and queues. Codex, Claude Code, agy and Pi can take either role through the same ACP executor. With project ACP profiles enabled, `arteld` runs a coordinator and developers directly on explicit `Request → tasks (RequestCard)` work without parent epics, continuing after the submitting CLI exits. New requests run under `review_flow_v1` (in-stage review fixes, intermediate acceptance, atomic `done` on `close`, while pre-v0.3.0 legacy requests keep their original workflow), support pre-close required acceptance checks (`requests checks|run-checks|waive-check`), follow-up continuations from verified revisions (`requests follow-up|chain`), separated progress summaries, scoped stdio MCP access for sandboxed Agy profiles (`artelctl mcp`), and live multi-project observation in read-only `arteltui` (`/v1/kanban/tasks` and «Поток»). For manually operated Pi sessions, the optional observer extension supports explicit task messages and owner questions. [Configure ACP and submit a request](docs/development.md#autonomous-requests-through-acp).

See the [changelog](CHANGELOG.md) for release notes, upcoming changes and upgrade instructions.

## Build and checks

Use Go 1.27.5, golangci-lint 2.16.0, make and Python 3. The separate manual Pi extension uses Node >=22.23.2, npm and Linux PTYs. With a newer Go installation, set `GOTOOLCHAIN=go1.27.5`. Set `GOLANGCI_LINT` to the pinned binary if needed.

```sh
make build                         # standalone daemon and CLI
npm --prefix integrations/pi-observer ci --ignore-scripts
make observer-build                # optional manual Pi extension
make check
```

Run `./build/bin/arteld` in the foreground on the laptop or VM. Use `./build/bin/artelctl` from a second shell on the same host.

```sh
./build/bin/arteld
./build/bin/artelctl status --json
./build/bin/artelctl snapshot --json
```

The daemon defaults to `${XDG_DATA_HOME:-$HOME/.local/share}/artel/v2` and `${XDG_CONFIG_HOME:-$HOME/.config}/artel/local-owner.token`. First startup creates a 32-byte random owner secret (64 hex characters plus newline), never replaces an existing credential, and refuses unsafe ownership/permissions or symlinks. Private directories must be 0700 and the token file 0600; existing permissions are not silently repaired. Do not print or copy the token into command arguments, URLs or logs.

A normal build runs one daemon per OS user. Use the [isolated CLI example](docs/development.md#isolated-cli-example) for a disposable instance with a private lock scope. The CLI discovers the local daemon and verifies its TLS identity before sending credentials. It supports `status|snapshot --json --endpoint https://127.0.0.1:PORT --token-file PATH`, read-only/explicit `init` ([guided setup with `artelctl init`](docs/development.md#guided-setup-and-attachment-with-artelctl-init)), and owner-only `projects profiles|attach|update-binding|register|list|readiness|preflight|smoke|worktrees` for onboarding, live binding updates, non-executing dependency/tool preflight, and confirmed merged-worktree cleanup ([first-run project setup](docs/development.md#register-the-project-and-prepare-profiles)); status reads public liveness, snapshot and projects read the private credential internally. A portable operator skill for Codex, Claude Code, agy, and Pi lives in [skills/artel/SKILL.md](skills/artel/SKILL.md) (note that published `v0.1.0` does not include `artelctl init`). Requests have bounded timeouts, no proxies/redirects, and nonzero exits on failures. Browser Origin requests and mismatched Host headers are rejected. The validated domain contract is in [api/openapi.yaml](api/openapi.yaml).

SQLite uses WAL, foreign keys, FULL synchronous commits and a persistent database instance UUID (schema v49); incompatible databases fail startup without recreation. Schema v35 enforces a strict fail-closed compatibility gate (`ErrIncompatibleLegacyEpicData`) for pre-v35 legacy epic data, followed by in-place migrations through v49 (`review_flow_v1`, `flow_units`, ACP handoff recovery, pre-close acceptance checks with FK-safe `block_reactions` rebuild, follow-up continuations/worktree cleanup with FK-safe `request_workspaces` rebuild, optional `Request` plan approval, Task Merge Train queue tables, v43 Closed-Loop Foundation tables, v44 `request_tech_ops`, `work_requests.execution_mode`, and FK-safe optional coordinator bindings in `project_acp_bindings`, v45 `request_numbers`, `work_requests.closed_at`, and `request_block_resolutions`, v46 unified monotonic request/card short numbering in `request_numbers` with a one-time projection backfill of existing rows without rewriting historical request or card payloads, v47 `request_event_deliveries` for per-consumer initiator event delivery confirmation, v48 `request_review_grants` for explicit bounded owner-audited review continuations, and v49 `request_review_pauses` plus `review_candidate_ready` events). Do not point the daemon at a legacy bot database.

Mutations require a UUID `Idempotency-Key`; edits/transitions require expected versions, and leaving queued also requires the queue version. Retry uncertain outcomes with the same key/payload. Snapshot queues are an array of `{project_id,queue_version,task_ids}` records. Audit `before`/`after` objects map `object-kind:UUID` keys to changed fields, including versions. History scans at most `limit` events (1–500, default 100) and advances `next_cursor` even when filters match nothing; task filters include queue events that change that task. SSE uses `instance_id` and `after` from a snapshot, sends compact invalidations, polls the persisted log every 100 ms and heartbeats every 15 seconds. Each stream buffers at most 100 events and disconnects writes blocked for 2 seconds; reconnect with a new snapshot or replay cursor. Wrong-instance/future cursors return `409 reset_required` before streaming. Snapshots exceeding 32 MiB fail with 413, never partial data. The OpenAPI 3.0.3 document is checked using the pinned Go kin-openapi validator (no downloaded CLI validator).

Start with the [product](PRODUCT.md) and [documentation index](docs/README.md). The [development guide](docs/development.md) covers running requests and optional manual Pi sessions. The [roadmap](docs/roadmap.md) tracks upcoming work and remaining live pilots after v0.8.5.
