# Artel Business Metrics Semantics and Store Projections

This document specifies the SQLite-backed metric projections implemented in [`internal/store`](../internal/store/metrics.go) for autonomous requests and cards, for use by the owner HTTP API, `artelctl` CLI (`artelctl stats project|request|task|agents`), and calling agents.

## Store Projection Entry Points

All projections execute inside a single `ReadOnly` SQLite transaction and evaluate live state and historical intervals against one consistent UTC `as_of` timestamp.

| Store Method | Query Type | Report Type | Suggested CLI View |
| --- | --- | --- | --- |
| `Store.ProjectMetrics` | `ProjectMetricsQuery` | `ProjectMetricsReport` | `artelctl stats project` |
| `Store.RequestMetrics` | `RequestMetricsQuery` | `RequestMetricsReport` | `artelctl stats request` |
| `Store.CardMetrics` | `CardMetricsQuery` | `CardMetricsReport` | `artelctl stats task` |
| `Store.AgentMetrics` | `AgentMetricsQuery` | `AgentMetricsReport` | `artelctl stats agents` |

`AgentMetricsQuery` supports optional UUID filters (`ProjectID`, `RequestID`, `CardID`), `Role` (`coordinator` | `developer`), `Adapter` (`codex` | `agy` | `pi` | `unknown`), and `Model` (exact configured model string or `unknown`). Invalid UUIDs or invalid filter tokens return `domain.Error{Code: "invalid_request"}`; missing or mismatched project/request/card IDs return `domain.Error{Code: "not_found"}`.

## Observation Time (`as_of`) and Half-Open Periods (`[from, to)`)

- **`as_of`**: defaults to `time.Now().UTC()` when omitted. All open intervals (`open` turns, open requests/cards, unanswered decisions, active blocks, current stage segments) end at `as_of`.
- **Half-open window `[from, to)`**:
  - When both `from` and `to` are provided, `to` must be strictly after `from`.
  - When `to <= as_of`, discrete point events satisfy `from <= ts < to` (or `ts < to` if `from` is nil), and continuous intervals clip to `[max(start, from), min(end, to))`. Adjacent periods `[T0, T1)` and `[T1, T2)` therefore partition point events and interval durations with zero double counting or gaps.
  - When `to` is nil or `to > as_of`, observations cannot exceed `as_of`: point events satisfy `ts <= as_of` (and `>= from` if set), and intervals clip to `[from, as_of]`.
  - **`live` snapshot**: `ProjectMetrics`, `RequestMetrics`, and `CardMetrics` always compute `live` at `as_of`, independent of `[from, to)`, because `acp_assignments` holds current scheduling state only.

## Live Monitoring (`live`)

At `as_of`, `live` exposes five operational queues/states plus summary counts:

1. **`running`**: `acp_assignments` in `setup` or `running`, enriched from the open `acp_turns` row (`claim_id`, `role`, `card_id`, `card_stage`, `turn_phase`, `adapter`, `adapter_version`, `profile_key`, `configured_model`, `configured_level_id`, `configured_level_value`, `claimed_at`, `prompt_started_at`, `elapsed_ms`, `setup_elapsed_ms`, `prompt_elapsed_ms`).
2. **`queued`**: `idle` assignments currently eligible for the ACP slot using the exact `eligibleACP` rules in [`internal/store/acp.go`](../internal/store/acp.go) (active unarchived project, request not `done`, no blocked assignment on the request, coordinator not blocked by an unanswered owner decision, developer on an `in_progress` request with ready dependencies, and `directed = 1` or `wake > consumed`). `queue_reason` is `"directed_message"` or `"ready_for_slot"`. `queued_since` / `elapsed_ms` are populated only when the start of the assignment's current continuous eligibility is established from durable SQLite timestamps, and remain `null` otherwise:
   - Directed wakes (`directed = 1`) use the **earliest** unconsumed `request_channel` message addressed to the participant after the last turn's `prompt_started_at`, so subsequent directed messages while continuously idle do not reset wait time.
   - Work wakes (`wake > consumed`) require established creation/transition/dependency timestamps and advance past prerequisite boundaries (`work_requests.started_at`, dependency `done` transitions, return-to-queue transitions). When both directed and work paths are active, the earlier timestamp wins.
   - Any suppression boundary advances `queued_since` to at least the latest release time (`lastTurnEnd`, request-level block `unblocked_at` / `released_block`, unanswered/answered coordinator owner decisions, and project unarchive events). If continuous eligibility cannot be established (pre-v10 unrecorded turns, pre-v11 missing `created_at` / unblock records, or missing dependency completion time), `queued_since` and `elapsed_ms` are `null`.
3. **`waiting_for_owner`**: unanswered `request_decisions` (`choice == ""`) on non-`done` requests (`blocker_kind: "owner_decision"`, `elapsed_ms = as_of - created_at`).
4. **`blocked`**: `acp_assignments` with `phase = 'blocked'`, with `blocked_since` (`coalesce(ended_at, reconciled_at)`), `elapsed_ms`, and structured `blocker` (`kind`: `"daemon_restart"` | `"timeout"` | `"setup_failure"` | `"stalled"` | `"turn_interrupted"` | `"assignment_blocked"`, plus `outcome`, `failure_kind`, `stop_reason`, `turn_phase`, `adapter`, `profile_key`, `configured_model`). No channel or stderr prose is included.
5. **`dependency_waiting`**: non-`done` cards on non-`done` requests with at least one dependency not in `"done"`, listing `unfinished_dependencies`, nullable `created_at`, and `elapsed_ms`.

## Flow, Backlog, Elapsed vs Effort, and Stage Time

- **Requests**:
  - `RequestMetrics` and `CardMetrics` return `flow.state = "not_created"` with `lead_time_ms: null`, `open_elapsed_ms: null`, and `queue_time_total_ms: null` when the queried period ends at or before `created_at` (including exclusive historical `to == created_at` and `as_of < created_at`).
  - `requests_incoming`: requests with `work_requests` `created_at` in the window.
  - `requests_completed`: requests with `state = 'done'` and `result.created_at` in the window.
  - `requests_backlog`: requests open at `end_at` (`created_at < to` and not `completed < to` when `to <= as_of`, or currently open at `as_of`), broken down into `todo`, `in_progress`, and `unknown_state` (legacy pre-v11 started/done requests with `started_at IS NULL` evaluated at a historical `to < as_of`).
  - `completed_request_lead_time`: full lifetime `completed_at - created_at` for requests completed in the window.
  - `open_request_elapsed`: `end_at - created_at` for requests in `requests_backlog`.
  - `completed_request_queue_time`: `started_at - created_at` for requests completed in the window (`unknown_count` incremented if `started_at IS NULL`).
  - `request_queue_time_in_period`: `[created_at, started_at or as_of)` clipped to `[from, to)` (`unknown_count` incremented if `started_at IS NULL` and state is not `todo`).
- **Cards**:
  - `cards_incoming`: cards with non-null `created_at` in the window; `cards_incoming_unknown_created` counts project/request cards lacking `created_at` (pre-v11 legacy rows).
  - `cards_completed`: cards entering final `"done"` state in the window (`cards_completed_unknown_time` if `state = 'done'` lacks a `"done"` transition).
  - `cards_backlog`: open cards at `end_at` across the 6 active stages (`planned`, `development`, `review`, `testing`, `pull_request`, `release`). Live backlog (`as_of`) always counts known current cards even if `created_at IS NULL`, reporting `unknown_created_at_cards`. Historical `to < as_of` counts pre-v11 cards that transitioned before `to` and reports those with neither `created_at` nor pre-`to` transitions in `unknown_existence_cards`.
  - `card_stage_time`: clipped duration per active stage (`planned`, `development`, `review`, `testing`, `pull_request`, `release`) with `known_cards` and `unknown_cards`. `total_ms` is `null` if and only if `known_cards == 0 && unknown_cards > 0`, and `0` when no cards touched that stage.
  - **`planned` split (`card_queue_time_in_period` vs `card_dependency_wait_in_period`)**: within clipped `planned` intervals, the union of sub-intervals where any `depends_on` card is not yet in `"done"` forms `dependency_wait_in_period`; its complement (`planned - dependency_wait`) forms `queue_time_in_period`. Multiple unfinished dependencies are merged before summing so `queue_time + dependency_wait == planned_time` without double counting.
- **Elapsed vs Active Agent Effort (`effort`)**:
  - **Elapsed** measures wall time a request, card, or open queue item existed. **Effort** measures active ACP turn execution time from `acp_turns`.
  - Effort intervals `[claimed_at, ended_at or as_of)` are clipped to `[from, to)`, allowing straddling turns to contribute exact clipped milliseconds to each overlapping period (`overlapping_turns`) while discrete turn counts (`claimed_turns`), reliability outcomes, and reported usage attribute once by `claimed_at`.
  - `coordinator` turns always carry `card_id = NULL` and stay request-scoped (never attributed to cards). `developer` turns carry `card_id = participant`.
  - Reconciled turns (`ended_at IS NULL && reconciled_at IS NOT NULL`, `daemon_restart`) **never** treat `reconciled_at - claimed_at` as active work: total/prompt durations remain unknown (`unknown_duration_turns`), while a confirmed `[claimed_at, prompt_started_at)` setup segment still counts in `setup_ms`.
  - `wall_clock_active_ms` merges known clipped turn intervals before summing; `total_ms` / `setup_ms` / `prompt_ms` / `wall_clock_active_ms` become `null` when `known == 0 && unknown > 0`.

## Waits and Blocks (`waits`)

- `owner_decision_wait_ms`: merged union of clipped `[created_at, answered_at or as_of)` decision intervals.
- `blocked_ms`: merged union of clipped `[coalesce(ended_at, reconciled_at), unblocked_at or as_of)` intervals for turns with `blocked = 1`. `unknown_block_intervals` counts currently blocked `acp_assignments` lacking an open blocked turn.
- `combined_human_wait_ms`: merged union of decision wait and blocked intervals.
- `overlap_ms`: `owner_decision_wait_ms + blocked_ms - combined_human_wait_ms`.
- `ProjectWaits` provides both `per_request_totals` (sum across requests) and `wall_clock` (union across all requests in the project).

## Quality (`quality`)

- `review_submissions`: transitions with `to = 'review'` in the window.
- `review_returns`: transitions with `from = 'review'` and `to = 'development'` in the window.
- `rework_returns`: transitions from `review | testing | pull_request | release` to `development` in the window.
- Completed-card cohort (`completed_cards` in window):
  - `reviewed_completed_cards`: completed cards with at least one `"review"` submission over their lifetime.
  - `unreviewed_completed_cards`: completed cards with zero `"review"` submissions (e.g., direct coordinator intervention to `"done"`).
  - `first_pass_accepted_cards`: reviewed completed cards with `submissions == 1` and `rework_returns == 0`.
  - `first_pass_acceptance_rate`: `first_pass_accepted_cards / reviewed_completed_cards` (`null` when `reviewed_completed_cards == 0`).
  - `completed_review_iterations`: total `"review"` submissions across `reviewed_completed_cards`.
  - `avg_iterations_per_reviewed_card`: `completed_review_iterations / reviewed_completed_cards` (`null` when `reviewed_completed_cards == 0`).

## Autonomy (`autonomy`)

- **Owner product decisions**:
  - `owner_decisions_asked`: decisions with `created_at` in the window.
  - `owner_decisions_answered`: decisions with non-empty `choice` and `answered_at` in the window.
  - `owner_decisions_open_at_end`: unanswered decisions (or answered at/after `end_at`) created before `end_at`. Unanswered decisions also contribute to `waiting_for_owner` and `owner_decision_wait_ms`.
- **Owner channel involvement** (`author = 'owner'`):
  - Initial request `create` and ordinary agent/coordinator actions are excluded.
  - `owner_messages`: every owner-authored `request_channel` message in the window is counted once.
  - `confirmed_operational_recoveries`: subset where `released_block = 1` (atomically set when the owner message releases a `phase = 'blocked'` assignment).
  - `other_owner_contact_messages`: remaining owner messages (`owner_messages - confirmed_operational_recoveries`), whose intent is not inferred from message text.
- **Completed request cohort**:
  - Assessed over each completed request's **whole history through completion** (not only events inside the completion period):
    - `completed_without_recorded_owner_help`: completed requests with zero answered decisions and zero owner messages.
    - `completed_decision_free`: completed requests with zero answered decisions.
    - `completed_confirmed_recovery_free`: completed requests with zero confirmed operational recoveries.
  - Share fields (`*_share`) are `null` when `completed_requests == 0` (undefined cohort share).

## Reliability (`reliability`)

Attributed strictly once per turn by `claimed_at` in the window:

- Outcome counters: `total_turns`, `open_turns`, `completed_turns`, `stalled_turns`, `failed_starts`, `timeouts`, `interruptions`, `daemon_restart_interruptions`, `released_turns`, `blocked_turns`, and `by_failure_kind`.
- Observable recoveries and chronological predecessor links (computed over full `(request_id, participant)` history before period or agent filtering, without inventing causality):
  - `automatic_setup_requeues`: `outcome = 'interrupted'`, `failure_kind = 'daemon_restart'`, `phase = 'setup'`.
  - `confirmed_owner_unblocks`: turns with `blocked = 1` and `unblocked_at IS NOT NULL`.
  - `follow_up_turns_after_failure`: claimed turns whose immediately preceding turn on the same `(request_id, participant)` closed with a non-`completed` outcome.
  - `follow_up_after_auto_requeue`: subset where the predecessor was an automatic setup requeue.
  - `follow_up_after_owner_unblock`: subset where the predecessor was blocked and later unblocked by the owner (`unblocked_at IS NOT NULL`).

## Usage, Coverage, Currencies, and Adapter Limitations (`usage`)

- `acp_turns` counts ACP turns separately from `model_calls`.
- Each integer counter (`model_calls`, `input_tokens`, `output_tokens`, `cached_read_tokens`, `cached_write_tokens`, `thought_tokens`, `total_tokens`) reports `{total, overflow, reported_turns, missing_turns, total_turns}`.
  - `total` is `null` when `reported_turns == 0` (missing data is never presented as zero) or when the summed total exceeds signed 64-bit integer range (`overflow: true`, leaving `reported_turns`, `missing_turns`, and `total_turns` exact). Representable sums up to `math.MaxInt64` preserve their exact integer `total` with `overflow: false`.
  - An explicit `0` reported by an adapter increments `reported_turns` and sums as `0`.
- `cost` groups finite non-negative amounts strictly by 3-letter currency (`by_currency`, sorted by `currency`, each `{currency, total, overflow, reported_turns}`) alongside `{reported_turns, missing_turns, total_turns}`. If a currency's finite sum overflows `float64` (`+Inf`/`NaN`), `total` is `null` and `overflow` is `true` (never saturated to `MaxFloat64`), preserving valid JSON and accurate coverage. Cumulative session costs are converted to per-turn deltas on write and invalidated across uncertain/interrupted turns; context occupancy `usage_update.used`/`size` is never treated as token usage.
- **Adapter limitations (established in Card 1)**:
  - **agy** (`agy 1.5.28` local ACP probe): schema supports `PromptResponse.usage` token fields (`inputTokens`, `outputTokens`, `cachedReadTokens`, `cachedWriteTokens`, `thoughtTokens`, `totalTokens`) and context occupancy updates (`used`/`size`), without ACP `currency` or `modelCalls` fields; live authenticated prompts were not run without real credentials.
  - **Codex / Pi**: `codex-acp` and `openma-pi-acp` were not on PATH during Card 1 local probing, so adapter-reported usage fields remain optional and adapter-dependent (`null` with `missing_turns` coverage whenever absent).

## Schema v11 and Known Limitations

- Schema v11 (`internal/store/metrics_schema.sql`) adds three internal columns without altering `/acp/v1/requests` wire JSON:
  - `work_requests.started_at` (set on `start`)
  - `request_cards.created_at` (set on `add-card`)
  - `request_channel.released_block` (set on owner unblock recovery; backfilled from v10 `acp_turns.unblocked_at` during migration)
- Pre-v11 legacy rows retain `NULL` for missing `started_at`/`created_at`; projections never synthesize missing timestamps and instead surface explicit unknown coverage counts.
- **Live-only assignment history**: `acp_assignments` stores current assignment state only, so historical queued-for-slot snapshots at arbitrary past timestamps are not available.
