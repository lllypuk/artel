# Artel

Artel is a local Go service with SQLite and an owner CLI. The owner manages projects, manual tasks and queues. Codex, agy and Pi can take either role through the same ACP executor. With project ACP profiles enabled, `arteld` runs a coordinator and developers for explicit requests after the submitting CLI exits. Their channel, owner decisions, card transitions and verified local revision are available through `artelctl requests`. For manually operated Pi sessions, the optional observer extension supports explicit task messages and owner questions. [Configure ACP and submit a request](docs/development.md#autonomous-requests-through-acp).

## Build and checks

Use Go 1.27.5, golangci-lint 2.16.0, make and Python 3. The separate manual Pi extension uses Node >=22.23.2, npm and Linux PTYs. With a newer Go installation, set `GOTOOLCHAIN=go1.27.5`. Set `GOLANGCI_LINT` to the pinned binary if needed.

```sh
make build                         # standalone daemon and CLI
npm --prefix integrations/pi-observer ci --ignore-scripts
make observer-build                # optional manual Pi extension
make check
make package-check  # Arch Linux
```

The Arch package ships `arteld`, `artelctl`, a user service unit, the license and the explicitly loaded Pi observer. Start the daemon and use the CLI from another shell.

```sh
./build/bin/arteld
./build/bin/artelctl status --json
./build/bin/artelctl snapshot --json
```

The daemon defaults to `${XDG_DATA_HOME:-$HOME/.local/share}/artel/v2` and `${XDG_CONFIG_HOME:-$HOME/.config}/artel/local-owner.token`. First startup creates a 32-byte random owner secret (64 hex characters plus newline), never replaces an existing credential, and refuses unsafe ownership/permissions or symlinks. Private directories must be 0700 and the token file 0600; existing permissions are not silently repaired. Do not print or copy the token into command arguments, URLs or logs.

Independent absolute `arteld --data-dir PATH --token-file PATH --listen 127.0.0.1:PORT` overrides support isolated instances (`PORT=0` reports the actual ephemeral address). CLI supports `status|snapshot --json --endpoint http://127.0.0.1:PORT --token-file PATH`; status reads public liveness, snapshot reads the private credential internally. Requests have bounded timeouts, no proxies/redirects, and nonzero exits on failures. Browser Origin requests and mismatched Host headers are rejected. The validated domain contract is in [api/openapi.yaml](api/openapi.yaml).

SQLite uses WAL, foreign keys, FULL synchronous commits and a persistent database instance UUID; incompatible databases fail startup without recreation. Do not point the daemon at a legacy bot database.

Mutations require a UUID `Idempotency-Key`; edits/transitions require expected versions, and leaving queued also requires the queue version. Retry uncertain outcomes with the same key/payload. Snapshot queues are an array of `{project_id,queue_version,task_ids}` records. Audit `before`/`after` objects map `object-kind:UUID` keys to changed fields, including versions. History scans at most `limit` events (1–500, default 100) and advances `next_cursor` even when filters match nothing; task filters include queue events that change that task. SSE uses `instance_id` and `after` from a snapshot, sends compact invalidations, polls the persisted log every 100 ms and heartbeats every 15 seconds. Each stream buffers at most 100 events and disconnects writes blocked for 2 seconds; reconnect with a new snapshot or replay cursor. Wrong-instance/future cursors return `409 reset_required` before streaming. Snapshots exceeding 32 MiB fail with 413, never partial data. The OpenAPI 3.0.3 document is checked using the pinned Go kin-openapi validator (no downloaded CLI validator).

See [development, observer provisioning/resume/bind/revoke/prune and isolated CLI examples](docs/development.md), [foundation evidence](docs/plans/completed/20261117-artel-v2-foundation-desktop.md) and [architecture direction](docs/architecture/20261117-artel-v2-direction.md). The [roadmap](docs/roadmap.md) tracks merged milestones and the next product step. `docs/plans/completed/` contains the completed foundation plan and historical bot plans; the latter are not active instructions. `docs/experiments/` is research, not a runtime dependency.
