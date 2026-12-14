# Service and CLI acceptance

Run `make test-acp-e2e` for the ACP request workflow. The test drives the owner CLI and two fixture adapters against an isolated daemon. It verifies both Git revisions in a review return, kills the daemon during the corrected handoff, answers one of two waiting owner decisions after independent work finishes, exercises interleaved A/B requests editing the same tracked file in isolated per-request Git worktrees across real daemon restarts while leaving dirty owner edits untouched, checks retained branches/results and unsplit role `profile_key` aggregation via `artelctl stats agents`, and verifies fail-closed workspace loss (moved-aside dirty worktree, zero directory recreation, zero repeated adapter invocations via an external invocation log across restart, sanitized channel notice, and `setup_failure` stats). [Setup and operator examples](../../docs/development.md#autonomous-requests-through-acp).

Run `make test-stats-e2e` for the owner stats CLI workflow against an isolated daemon and fixture adapters. It verifies live monitoring (`running`, `queued`, `waiting_for_owner`), completed work with review returns and partial USD cost deltas, completely missing usage (`null`, never zero), `artelctl stats agents` `--profile` filtering, historical `[from, to)` windows, and rejection of scoped assignment credentials. [Metrics semantics and CLI examples](../../docs/metrics.md).

Run `make test-notifications-e2e` for the owner event stream and passive `agterm` `notify_only` notification workflow against an isolated daemon, loopback streaming proxy, deterministic ACP adapters, and a fake `agtermctl` binary. It verifies `requests events|watch` and `notifications receive` with `--cursor-file`, mid-stream SSE disconnect and duplicate-frame replay deduplication, passive `agtermctl notify <artel:kind:uuid> --title Artel --target <canonical_uuid> --socket <sock>` delivery with zero sensitive text or secrets in `argv`/signals/NDJSON and strict child OS environment allowlist (dropping `ARTEL_*`/`AGTERM_*`/arbitrary vars), rejection of legacy `codex` bindings (`unsupported_client`), implicit ambient/active/prefix selectors, and legacy CLI flags (`--codex-bin`/`--resume`/`--window`), non-redirection of queued items across rebinding, owner-only `notifications details` lookup alongside `notifications confirm` before `requests answer` with zero pre-answer turn execution and single-turn resumption after answer, `session_busy` backoff, `SIGKILL` during `delivering` (`daemon_restart` -> `unknown`), `ambiguous_exit` -> `unknown` without blind retries and explicit `notifications resolve`, `work_blocked` + unblock recovery, answered-before-delivery (`superseded` with zero `agtermctl` calls), late binding to open and completed requests, `decision_delivery` metrics alongside `waits.owner_decision_wait_ms`, and auth/manual-Pi isolation. [Setup and first-run guide](../../docs/development.md#request-events-sse-watch-and-external-notifications-agterm).

Run `make test-e2e` with the pinned observer dependencies installed. The runner builds the daemon and CLI and exercises them through HTTP and a real Pi PTY with a deterministic local provider. Fixtures own their processes, use private temporary directories and have bounded deadlines. The negative observer run checks cleanup after an intentional failure.

The independent owner HTTP oracle checks candidate/bound identities and activity,
working/overlapping tools/UI wait/settled, daemon SIGKILL/restart, offline latest-state
catch-up, same-runtime reconnect, fork/new/reload without inherited binding, explicit
rebind, Pi SIGKILL to stale, old-generation rejection, prune/restart retirement,
revocation and database replacement with the same credential verifier. A private
Unix forwarding fixture loses an accepted report ACK; the real bridge's identical
retry is observed as duplicate. A second wire-level duplicate preserves last_seen.
The real 8-payload and 1024-identity quotas are exhausted via HTTP, then CLI
provisions a new credential for an explicit bind and revocation of the old one.
A populated manual snapshot (tasks, queue, versions, event cursor) is unchanged.

The delivery and owner-question scenarios use the same headless interfaces. The result scenario commissions one task, submits local Git candidates with the CLI and attaches a synthetic review.
