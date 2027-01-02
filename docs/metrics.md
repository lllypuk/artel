# Artel Business Metrics Semantics and Store Projections

This document specifies the SQLite-backed metric projections implemented in [`internal/store`](../internal/store/metrics.go) for autonomous requests and cards, for use by the owner HTTP API, `artelctl` CLI (`artelctl stats project|request|reviews|task|agents`), and calling agents.

## Store Projection Entry Points

All projections execute inside a single `ReadOnly` SQLite transaction; when `as_of` is omitted, the store captures `time.Now().UTC()` after acquiring the database connection and establishing that transaction's read snapshot, so live state and historical intervals evaluate against one consistent committed snapshot.

| Store Method | Query Type | Report Type | Suggested CLI View |
| --- | --- | --- | --- |
| `Store.ProjectMetrics` | `ProjectMetricsQuery` | `ProjectMetricsReport` | `artelctl stats project` |
| `Store.RequestMetrics` | `RequestMetricsQuery` | `RequestMetricsReport` | `artelctl stats request` |
| `Store.RequestReviewsMetrics` | `RequestReviewsMetricsQuery` | `RequestReviewsMetricsReport` | `artelctl stats reviews` |
| `Store.CardMetrics` | `CardMetricsQuery` | `CardMetricsReport` | `artelctl stats task` |
| `Store.AgentMetrics` | `AgentMetricsQuery` | `AgentMetricsReport` | `artelctl stats agents` |

`AgentMetricsQuery` supports optional UUID filters (`ProjectID`, `RequestID`, `CardID`), `Role` (`coordinator` | `developer`), `Adapter` (`codex` | `agy` | `pi` | `claude` | `unknown`), `ProfileKey` (exact opaque `profile_key` string or `unknown`), and `Model` (exact configured model string or `unknown`). Invalid UUIDs or invalid filter tokens return `domain.Error{Code: "invalid_request"}`; missing or mismatched project/request/card IDs return `domain.Error{Code: "not_found"}`. Filters apply to matching turns before aggregation so `totals`, `groups`, and coverage always match the filtered slice.

## Observation Time (`as_of`) and Half-Open Periods (`[from, to)`)

- **`as_of`**: defaults to `time.Now().UTC()` captured inside the store's `ReadOnly` SQLite transaction after acquiring the database connection and establishing the read snapshot. All open intervals (`open` turns, open requests/cards, unanswered decisions, active blocks, current stage segments) end at `as_of`.
- **Half-open window `[from, to)`**:
  - When both `from` and `to` are provided, `to` must be strictly after `from`.
  - When `to <= as_of`, discrete point events satisfy `from <= ts < to` (or `ts < to` if `from` is nil), and continuous intervals clip to `[max(start, from), min(end, to))`. Adjacent periods `[T0, T1)` and `[T1, T2)` therefore partition point events and interval durations with zero double counting or gaps.
  - When `to` is nil or `to > as_of`, observations cannot exceed `as_of`: point events satisfy `ts <= as_of` (and `>= from` if set), and intervals clip to `[from, as_of]`.
  - **`live` snapshot**: `ProjectMetrics`, `RequestMetrics`, and `CardMetrics` compute `live` against `as_of`, independent of `[from, to)`, because `acp_assignments` holds current scheduling state only. Because omitted `as_of` is captured inside the read transaction after pinning the SQLite snapshot, `live` cannot observe claims or prompt starts committed after `window.as_of`.

## Live Monitoring (`live`)

At `as_of`, `live` exposes five operational queues/states plus summary counts:

1. **`running`**: `acp_assignments` in `setup` or `running`, enriched from the open `acp_turns` row (`claim_id`, `role`, `card_id`, `card_stage`, `turn_phase`, `adapter`, `adapter_version`, `profile_key`, `configured_model`, `configured_level_id`, `configured_level_value`, `claimed_at`, `prompt_started_at`, `elapsed_ms`, `setup_elapsed_ms`, `prompt_elapsed_ms`).
2. **`queued`**: `idle` assignments currently eligible for the ACP slot using the exact `eligibleACP` rules in [`internal/store/acp.go`](../internal/store/acp.go) (active unarchived project, supported request protocol, request not `done`, no blocked assignment, pending/running review, or active acceptance check on the request, coordinator not blocked by an unanswered owner decision, developer on an `in_progress` request, and either `directed = 1` or a work wake `wake > consumed`; for developers, work wakes require ready dependencies and either `"planned"`/`"development"` or—in `review_flow_v1`—a post-submission stage with `review_status == "rework_requested"`, whereas directed messages bypass both conditions and may place a card in both `queued` (`queue_reason: "directed_message"`) and `dependency_waiting` simultaneously). `queue_reason` is `"setup_retry_backoff"` when waiting on a durable pre-prompt retry deadline (`retry_after` > `as_of`), otherwise `"directed_message"` or `"ready_for_slot"`. `retry_after` holds the UTC RFC3339Nano backoff deadline while `queue_reason == "setup_retry_backoff"` (`null` otherwise), and `setup_retry_count` reports the current consecutive pre-prompt setup retry counter persisted on `acp_assignments`. `queued_since` / `elapsed_ms` are populated only when the start of the assignment's current continuous eligibility is established from durable SQLite timestamps, and remain `null` otherwise:
   - Directed wakes (`directed = 1`) use the **earliest** unconsumed `request_channel` message addressed to the participant after the last turn's `prompt_started_at`, so subsequent directed messages while continuously idle do not reset wait time.
   - Work wakes (`wake > consumed`) require established creation/transition/dependency timestamps and advance past prerequisite boundaries (`work_requests.started_at`, dependency availability transitions—intermediate `accept`/`close_done` in `review_flow_v1` or `done` in legacy—and return-to-queue / `rework` transitions). In `review_flow_v1`, coordinator work wakes follow `submit`, `resubmit`, `accept`, and `dependency_invalidated` transitions (plus answered decisions, integrated reviews, non-hard-blocking acceptance-check completions, and coordinator-waking owner waivers). When a pending directed wake overlaps or touches a developer's eligible work interval (ready dependencies plus `"planned"`/`"development"` or in-stage `rework_requested`), continuous eligibility keeps the earlier work start across a subsequent dependency revocation/reopen, re-acceptance/re-completion, or stage exit; a real gap before the directed message resets eligibility to the directed wake. An acceptance during a coordinator turn can cause a wake only if the turn ends with a confirmed handoff. A directed developer message does not cancel a coordinator wake for a submitted card ready for re-verification. If a block prevents dispatch, that wake is retained but queue time starts no earlier than owner recovery. A final acceptance during a block does not by itself queue closure. When the developer's reply on the accepted card releases the final coordinator wake, that wait starts at the end of the reply turn, not at owner recovery. When both paths are active for a coordinator, the earlier timestamp wins.
   - Any suppression boundary advances `queued_since` to at least the latest release time (`lastTurnEnd`, request-level block `unblocked_at` / `released_block` / acceptance-check block resolution `resolved_at`, integrated review `finished_at` and acceptance-check `finished_at` even for directed messages, unanswered/answered coordinator owner decisions, and project unarchive events). If continuous eligibility cannot be established (pre-v10 unrecorded turns, pre-v11 missing `created_at` / unblock records, or missing dependency availability/completion time), `queued_since` and `elapsed_ms` are `null`.
3. **`waiting_for_owner`**: unanswered `request_decisions` (`choice == ""`) on non-`done` requests (`blocker_kind: "owner_decision"`, `elapsed_ms = as_of - created_at`).
4. **`blocked`**: `acp_assignments` with `phase = 'blocked'`, with `blocked_since` (`coalesce(ended_at, reconciled_at)` for ACP turn blocks, or the active participant `work_blocked` event timestamp for `review` / `acceptance_check` / non-turn `acp` blocks — never resurrecting an already-unblocked historical turn), `elapsed_ms`, and structured `blocker` (`kind`: `"daemon_restart"` | `"timeout"` | `"setup_failure"` | `"stalled"` | `"turn_interrupted"` | `"assignment_blocked"` | `"acceptance_check_failed"` | `"acceptance_check_unavailable"` | `"acceptance_check_timed_out"` | `"acceptance_check_interrupted"` | `"acceptance_check_error"` | `"acceptance_check_blocked"` | `"review_failed"` | `"review_degraded"` | `"review_error"` | `"review_interrupted"` | `"review_blocked"`, optional `block_source` (`"acp"` | `"review"` | `"acceptance_check"`), optional `event_id`, optional `review_id`, plus turn fields `outcome`, `failure_kind`, `stop_reason`, `turn_phase`, `adapter`, `profile_key`, `configured_model` which remain `null` on non-turn event blocks). Informational `work_blocked` events with empty `participant` are excluded from `live.blocked` and turn-based `reliability.blocked_turns`. No channel or stderr prose is included.
5. **`dependency_waiting`**: non-`done` cards on non-`done` requests with at least one unsatisfied dependency (lacking valid intermediate acceptance with matching transitive dependency chain in `review_flow_v1`, not in `"done"` in legacy requests, or all dependencies marked unfinished for an unsupported `protocol_version`), listing `unfinished_dependencies`, nullable `created_at` (the card creation timestamp), and `elapsed_ms` (measuring the current uninterrupted wait while the card is non-`done` and at least one dependency is unsatisfied, clamped to `>= 0` or `null` when card creation time is missing or uncertain dependency availability/completion can affect the wait start).

## Flow, Backlog, Elapsed vs Effort, and Stage Time

- **Requests**:
  - `RequestMetrics` returns `flow.state = "not_created"` with `started_at: null`, `completed_at: null`, `lead_time_ms: null`, `open_elapsed_ms: null`, `queue_time_total_ms: null`, and `queue_time_in_period_ms: 0` when the queried period ends at or before `created_at` (including exclusive historical `to == created_at` and `as_of < created_at`).
  - `requests_incoming`: requests with `work_requests` `created_at` in the window.
  - `requests_completed`: requests with `state = 'done'` and `result.created_at` in the window.
  - `requests_backlog`: requests open at `end_at` (`created_at < end_at` and not `completed_at < end_at` when `to <= as_of`, or `created_at <= as_of` and not `completed_at <= as_of` otherwise), with state derived from timestamps (`todo`, `in_progress`, and `unknown_state` for legacy pre-v11 rows lacking `started_at` when evaluated under `to <= as_of` or with `completed_at` after `as_of`, while preserving `in_progress` at non-strict `as_of` when `completed_at IS NULL` and current state is `in_progress`).
  - `external_closed_at` is a report field derived from `work_requests.record` → `external_closure.closed_at` (not a separate SQLite column) that serves as a separate backlog cutoff for requests closed outside Artel. Exclude the request and its unfinished cards from backlog when `external_closed_at < to` for historical windows (`to <= as_of`), or when `external_closed_at <= as_of` otherwise. The cutoff leaves completion counts and card stages intact.
  - `completed_request_lead_time`: full lifetime `completed_at - created_at` for requests completed in the window.
  - `open_request_elapsed`: `end_at - created_at` for requests in `requests_backlog`.
  - `completed_request_queue_time`: `started_at - created_at` for requests completed in the window (`unknown_count` incremented if `started_at IS NULL`).
  - `request_queue_time_in_period`: `[created_at, started_at or as_of)` clipped to `[from, to)` (`unknown_count` incremented if `started_at IS NULL` and state is not `todo`).
- **Cards**:
  - `CardMetrics` (and `RequestMetrics.cards[]`) returns `state = "not_created"` with `completed_at: null`, `lead_time_ms: null`, `open_elapsed_ms: null`, and zeroed `queue_time_in_period`, `dependency_wait_in_period`, and `stage_time` buckets (`{"total_ms": 0, "known_cards": 0, "unknown_cards": 0}`) when the queried period ends at or before `created_at` (including exclusive historical `to == created_at` and `as_of < created_at`). When replaying transitions through `end_at` places a card in `"done"`, per-card `completed_at` (and `lead_time_ms` when `created_at` is known) uses the transition starting that `"done"` interval—preserving historical completion timing across later reopens or re-completions, and remaining `null` if no entering `"done"` transition exists—while aggregate `cards_completed` / `completed_card_lead_time` still count cards entering final `"done"` state in the window.
  - `cards_incoming`: cards with non-null `created_at` in the window; `cards_incoming_unknown_created` counts project/request cards lacking `created_at` (pre-v11 legacy rows).
  - `cards_completed`: cards entering final `"done"` state in the window (`cards_completed_unknown_time` if `state = 'done'` lacks a `"done"` transition).
  - `cards_backlog`: open cards at `end_at` across the 6 active stages (`planned`, `development`, `review`, `testing`, `pull_request`, `release`), replaying card transitions through `end_at` (`< to` when `to <= as_of`, or `<= as_of` otherwise). Pre-v11 cards lacking `created_at` replay transitions through `end_at` and report `unknown_created_at_cards`; if all transitions occur after `end_at` (or under `to <= as_of` with no transitions) they are counted in `unknown_existence_cards` (and `CardFlow.state = "unknown"`), while at non-strict `as_of` with zero transitions they keep current stage under `unknown_created_at_cards`.
  - `card_stage_time`: clipped duration per active stage (`planned`, `development`, `review`, `testing`, `pull_request`, `release`) with `known_cards` and `unknown_cards`. `total_ms` is `null` if and only if `known_cards == 0 && unknown_cards > 0`, and `0` when no cards touched that stage. In `review_flow_v1`, in-stage transitions (`accept`, `rework`, `resubmit`, `dependency_invalidated`, where `from == to`) concatenate contiguously onto the same stage interval, so changing action within a stage never resets stage age or splits duration.
  - **`planned` split (`card_queue_time_in_period` vs `card_dependency_wait_in_period`)**: within clipped `planned` intervals, the union of sub-intervals where any `depends_on` card is not yet available forms `dependency_wait_in_period`; its complement (`planned - dependency_wait`) forms `queue_time_in_period`. In `review_flow_v1`, a dependency's availability intervals (`depReadyIntervals`) are reconstructed from `CardTransition.action`: `accept` and `close_done` open/keep availability, `stage_advance` preserves prior acceptance, and `rework`, `dependency_invalidated`, `submit`, `resubmit`, `start`, or `approve_consultation` revoke availability—so dependency revocation cleanly re-opens dependency wait intervals until re-acceptance. Legacy requests (`protocol_version == ""`) continue to measure dependency availability by `"done"` intervals (`doneIntervals`). Multiple unfinished dependencies are merged before summing so `queue_time + dependency_wait == planned_time` holds on exact continuous durations before millisecond truncation without double counting; because `planned`, `queue_time_in_period`, and `dependency_wait_in_period` are each independently truncated to whole milliseconds, the reported millisecond components can sum to less than the reported `planned` duration (for example, a 1ms `planned` interval split into 0.6ms of dependency wait and 0.4ms of queue time reports `1`ms planned and `0`ms for each component).
- **Elapsed vs Active Agent Effort (`effort`)**:
  - **Elapsed** measures wall time a request, card, or open queue item existed. **Effort** measures active ACP turn execution time from `acp_turns`.
  - Effort intervals `[claimed_at, ended_at or as_of)` are clipped to `[from, to)`, allowing straddling turns to contribute exact clipped milliseconds to each overlapping period (`overlapping_turns`) while discrete turn counts (`claimed_turns`), reliability outcomes, and reported usage attribute once by `claimed_at`.
  - `coordinator` turns always carry `card_id = NULL` and stay request-scoped (never attributed to cards). `developer` turns carry `card_id = participant`.
  - Reconciled turns (`ended_at IS NULL && reconciled_at IS NOT NULL`, `daemon_restart`) **never** treat `reconciled_at - claimed_at` as active work: total/prompt durations remain unknown (`unknown_duration_turns`), while a confirmed `[claimed_at, prompt_started_at)` setup segment still counts in `setup_ms`. Across both normal and reconciled turns, `prompt_known_turns` and `prompt_unknown_turns` count only turns whose prompt interval overlaps the reporting window (setup-only windows ending at or before `prompt_started_at` report `0` prompt turns and `prompt_ms: 0`, while reconciled turns still report `unknown_duration_turns` with `total_ms: null` and `wall_clock_active_ms: null`).
  - `wall_clock_active_ms` merges known clipped turn intervals before summing; `total_ms` / `setup_ms` / `prompt_ms` / `wall_clock_active_ms` become `null` when `known == 0 && unknown > 0`.

## Waits and Blocks (`waits`)

- `owner_decision_wait_ms`: merged union of clipped `[created_at, answered_at or as_of)` decision intervals.
- `blocked_ms`: merged union of clipped `[coalesce(ended_at, reconciled_at), unblocked_at or as_of)` intervals for turns with `blocked = 1` (ACP turn blocks only). `unknown_block_intervals` counts currently blocked `acp_assignments` lacking an open blocked turn.
- `event_blocked_ms`: merged union of clipped non-ACP event-sourced block intervals (`request_events` with `kind = 'work_blocked'` and `block_source IN ('review','acceptance_check')`, bounded by matching owner block-release message, durable resolution `resolved_at`, or closure/window end).
- `total_blocked_ms`: merged union of ACP turn block intervals (`blocked_ms`) and non-ACP event block intervals (`event_blocked_ms`), without double-counting overlap.
- `external_closed_at` caps the decision and block wait intervals above before clipping them to the reporting window. Closure at exactly `to` falls outside the historical window, so decisions still unanswered at that boundary remain in the open count. Closure at exactly `as_of` ends open waits and clears the open decision count for an inclusive snapshot.
- `combined_human_wait_ms`: merged union of decision wait and ACP turn blocked intervals (`owner_decision_wait_ms` and `blocked_ms`, preserved unchanged).
- `overlap_ms`: `owner_decision_wait_ms + blocked_ms - combined_human_wait_ms`.
- `ProjectWaits` provides both `per_request_totals` (sum across requests) and `wall_clock` (union across all requests in the project), including `event_blocked_ms` and `total_blocked_ms`.

## Decision Delivery Latency (`decision_delivery`)

`ProjectMetricsReport` and `RequestMetricsReport` include `decision_delivery` (`DecisionDeliveryMetrics`, backed by schema v16 `request_notifications` and `request_notification_attempts`) alongside unchanged `waits.owner_decision_wait_ms`. Counts are computed per owner decision, not per delivery attempt:

- **Explicit confirmation boundary**: Only explicit confirmation (`confirmed_at <= answered_at` within the reporting boundary) produces confirmed durations (`time_to_confirmation` and `confirmation_to_answer`). External client acceptance (for example, `agtermctl notify` exit `0`, which records `queued`) and answering a decision directly without confirmation do not populate `confirmed_at`.
- **Non-negative late confirmations**: If confirmation arrives after `answered_at`, the decision is classified as `answered_before_confirmation` (`unconfirmed_decisions`), avoiding negative `confirmation_to_answer` durations.
- **Period attribution and `null` semantics**:
  - Decisions created in `[from, to)` contribute to `total_decisions`, `confirmed_decisions` / `unconfirmed_decisions`, and `time_to_confirmation` (`known_count` / `unknown_count`, measuring `confirmed_at - decision.created_at`).
  - Decisions answered in `[from, to)` contribute to `confirmation_to_answer` (`known_count` when confirmed at or before `answered_at`, measuring `answered_at - confirmed_at`; `unknown_count` when unconfirmed).
  - `total_ms`, `avg_ms`, `min_ms`, and `max_ms` are `null` when `known_count == 0` (missing confirmation is never reported as `0`).
- **Historical window stability**: For unconfirmed decisions created in the window, the breakdown (`queued_unconfirmed`, `pending`, `delivering`, `unknown_outcome`, `answered_before_confirmation`, `unbound`, `dismissed_or_superseded`) is reconstructed from notification creation, queued/confirmed/superseded/dismissed, and per-attempt `started_at` / `finished_at` / `resolved_at` timestamps at window end so later resolves or confirmations after `to` never mutate prior period reports.

## Quality (`quality`)

Quality counters evaluate each card's transitions according to its parent request's `protocol_version`:

- **`review_flow_v1` requests** (counted from structured `CardTransition.action` markers without guessing from `reason` or `from == to`):
  - `review_submissions`: transitions with `action == "submit"` or `action == "resubmit"` in the window (falling back to `from == "development" && to == "review"` if `action` is empty).
  - `review_returns`: transitions with `action == "rework"` and `from == "review"` in the window.
  - `rework_returns`: transitions with `action == "rework"` and `from` in `review | testing | pull_request | release` in the window. A `rework` from `review` increments both `review_returns` and `rework_returns`; a `rework` from `testing`, `pull_request`, or `release` increments `rework_returns` only (and is classified separately from legacy `done -> development` reopens in TUI acceptance via `OtherPostReview`).
  - `dependency_invalidated`, `accept` (initial or repeated), `stage_advance`, `start`, `approve_consultation`, and `close_done` increment **zero** quality counters.
  - Example: one initial `submit`, two `rework` returns from `review`, two `resubmit` submissions, intermediate `accept`, and atomic `close_done` produce `review_submissions: 3`, `review_returns: 2`, `rework_returns: 2`, and `completed_cards: 1`.
- **Legacy pre-v0.3.0 requests (`protocol_version == ""`, preserved unchanged)**:
  - `review_submissions`: transitions with `to = 'review'` in the window.
  - `review_returns`: transitions with `from = 'review'` and `to = 'development'` in the window.
  - `rework_returns`: transitions from `review | testing | pull_request | release | done` to `development` in the window.
- Completed-card cohort (`completed_cards` in window):
  - `reviewed_completed_cards`: completed cards with at least one review submission over their lifetime (`submit`/`resubmit` in `review_flow_v1`, or `to = 'review'` in legacy).
  - `unreviewed_completed_cards`: completed cards with zero review submissions (e.g., historical pre-hardening records without a review submission transition).
  - `first_pass_accepted_cards`: reviewed completed cards with `submissions == 1` and `rework_returns == 0`.
  - `first_pass_acceptance_rate`: `first_pass_accepted_cards / reviewed_completed_cards` (`null` when `reviewed_completed_cards == 0`).
  - `completed_review_iterations`: total review submissions across `reviewed_completed_cards`.
  - `avg_iterations_per_reviewed_card`: `completed_review_iterations / reviewed_completed_cards` (`null` when `reviewed_completed_cards == 0`).
- Per-card quality (`CardMetrics.quality` and `RequestMetrics.cards[].quality`): replays `lifetime_review_submissions` and `lifetime_rework_returns` through `end_at` using the request's protocol rules and populates `first_pass_accepted` (`lifetime_review_submissions == 1 && lifetime_rework_returns == 0`) whenever the card's replayed state at `end_at` is `"done"` with a known entering `"done"` transition and `lifetime_review_submissions > 0` (`null` otherwise), whereas aggregate `QualityMetrics` uses the final-`"done"` cohort in the window.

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

## External Completion Outside Artel (`external_completion`)

`RequestMetricsReport` (`GET /v1/stats/requests/{request}`, `artelctl stats request`) exposes a separate nullable top-level field `external_completion` backed by schema v23 `request_external_completions` (written exclusively by the owner via `PUT /acp/v1/requests/{request}/external-completion` / `artelctl requests external-completion`):

- **Claimed vs observed separation**:
  - `claimed.revision`: caller-declared full lowercase hex Git SHA (40-char SHA-1 or 64-char SHA-256), syntax-checked only; Artel never runs Git and never confirms commit existence or publication.
  - `claimed.assistance_source`: caller-declared source of outside help (`"human"` | `"initiator_agent"` | `"unknown"`), defaulting to `"unknown"` when omitted. Owner credentials alone never prove human participation and are never mapped to `"human"`. No free-text fields, dialogue, or secrets are accepted.
  - `observed.recorded_at`: server-captured UTC RFC3339Nano timestamp of the first accepted write (preserved unchanged on identical repeats).
  - `observed.recorded_by_credential`: always `"owner"`, documenting the observed API credential scope separately from `claimed.assistance_source`.
- **Strict non-interference with published metrics and lifecycle**:
  - Recording an external completion never changes `work_requests.state`, `flow.state`, `flow.completed_at`, `live.blocked`, `waits`, `quality`, `reliability`, `usage`, `autonomy` (`owner_messages`, `confirmed_operational_recoveries`, `completed_without_recorded_owner_help`), or `ProjectMetricsReport` (`flow.requests_completed`, `autonomy.completed_requests`, `autonomy.completed_without_recorded_owner_help`), and never wakes agents or replaces standard acceptance.
- **Absence and period semantics**:
  - `external_completion` is `null` when no external completion has been recorded for the request or when a bounded reporting window ends at or before `observed.recorded_at` (`recorded_at >= to` for `to <= as_of`, or `recorded_at > as_of`), preserving historical window stability. For unbounded queries (`from`/`to` omitted), any committed record is returned (`recorded_at <= as_of`).

## Reliability (`reliability`)

Attributed strictly once per turn by `claimed_at` in the window:

- Phase split & outcome counters: `total_turns` (`setup_only_attempts + prompted_turns`), `setup_only_attempts` (attempts that never reached `StartACPPrompt`, with `phase = 'setup'` and `prompt_started_at IS NULL`), `prompted_turns` (actual work turns where `StartACPPrompt` transitioned `phase = 'running'` / `prompt_started_at IS NOT NULL`), `open_turns`, `completed_turns`, `stalled_turns`, `failed_starts`, `timeouts`, `interruptions`, `daemon_restart_interruptions`, `released_turns`, `blocked_turns`, and `by_failure_kind`.
- Observable recoveries by durable `recovery_mode` and chronological predecessor links (computed over full `(request_id, participant)` history before period or agent filtering, without inventing causality):
  - `by_recovery_mode`: counts of recovered turns keyed by durable recovery method (`"automatic_setup_retry"` for `EX_TEMPFAIL`, `"automatic_setup_missing_model_retry"` for continuation fresh-session retry after missing model option in valid non-empty `configOptions`, `"automatic_restart_requeue"`, `"owner_unblock"`).
  - `automatic_setup_retries`: pre-prompt transient setup failures automatically rescheduled by the live daemon (`recovery_mode IN ('automatic_setup_retry', 'automatic_setup_missing_model_retry')`, `blocked = 0`).
  - `automatic_setup_requeues`: `phase = 'setup'` turns requeued across daemon restart within budget (`outcome = 'interrupted'`, `failure_kind = 'daemon_restart'`, `blocked = 0`, `recovery_mode = 'automatic_restart_requeue'`).
  - `confirmed_owner_unblocks`: turns with `blocked = 1` and `unblocked_at IS NOT NULL` (`recovery_mode = 'owner_unblock'`). A failed block followed by a confirmed `owner_unblock` counts here even when the blocked turn itself completed with another outcome; it is not proof of human participation, only a recorded owner-authorized unblock.
  - `owner_unblocks_per_100_completed_turns`: nullable rate `100 × confirmed_owner_unblocks / completed_turns`, attributed by the same `claimed_at` window as the other reliability counters. It is `null` when `completed_turns == 0` (for example an empty window or a window with only open, blocked or failed turns); a window with completed turns and no unblocks reports an explicit `0`. The example `1` confirmed unblock across `20` completed turns gives `5`. This is a rate per 100 completed turns, not a percentage of users, and it never replaces the absolute `confirmed_owner_unblocks` and `completed_turns` counters. Fixture acceptance does not demonstrate lower manual effort in operations, and confirmed owner unblocks are not treated as proven human participation.
  - `handoff_fact_messages`: count of server-side handoff fact messages from v38 `acp_handoff_fact_messages`, attributed once by the linked turn's `claimed_at` in `[from, to)`. Loading joins each marker to its `claim_id` without multiplying turn rows, so `total_turns`, `completed_turns`, `usage`, and cost are never inflated: a server-side handoff fact creates no additional model call, session, `session/prompt`, `acp_turns` row, or grant. Public metrics expose only this count; claim IDs, receipt keys, session identifiers, profile contents, and message text are never returned.
  - `follow_up_turns_after_failure`: claimed turns whose immediately preceding turn on the same `(request_id, participant)` closed with a non-`completed` outcome.
  - `follow_up_after_setup_retry`: subset where the predecessor was recovered via `automatic_setup_retry` or `automatic_setup_missing_model_retry`.
  - `follow_up_after_auto_requeue`: subset where the predecessor was recovered via `automatic_restart_requeue`.
  - `follow_up_after_owner_unblock`: subset where the predecessor was blocked and later unblocked by the owner (`owner_unblock`).

## Usage, Coverage, Currencies, and Adapter Limitations (`usage`)

- `acp_turns` counts ACP turns separately from `model_calls`.
- Each integer counter (`model_calls`, `input_tokens`, `output_tokens`, `cached_read_tokens`, `cached_write_tokens`, `thought_tokens`, `total_tokens`) reports `{total, overflow, reported_turns, missing_turns, total_turns}`.
  - `total` is `null` when `reported_turns == 0` (missing data is never presented as zero) or when the summed total exceeds signed 64-bit integer range (`overflow: true`, leaving `reported_turns`, `missing_turns`, and `total_turns` exact). Representable sums up to `math.MaxInt64` preserve their exact integer `total` with `overflow: false`.
  - An explicit `0` reported by an adapter increments `reported_turns` and sums as `0`.
- `cost` groups finite non-negative amounts strictly by 3-letter currency (`by_currency`, sorted by `currency`, each `{currency, total, overflow, reported_turns}`) alongside `{reported_turns, missing_turns, total_turns}`. If a currency's finite sum overflows `float64` (`+Inf`/`NaN`), `total` is `null` and `overflow` is `true` (never saturated to `MaxFloat64`), preserving valid JSON and accurate coverage. Cumulative session costs are converted to per-turn deltas on write and invalidated across uncertain/interrupted turns; context occupancy `usage_update.used`/`size` is never treated as token usage.
- **Adapter limitations**:
  - **agy** (`agy 1.5.28` local ACP probe): schema supports `PromptResponse.usage` token fields (`inputTokens`, `outputTokens`, `cachedReadTokens`, `cachedWriteTokens`, `thoughtTokens`, `totalTokens`) and context occupancy updates (`used`/`size`), without ACP `currency` or `modelCalls` fields; live authenticated prompts were not run without real credentials.
  - **Codex / Pi**: `codex-acp` and `openma-pi-acp` were not on PATH during Card 1 local probing, so adapter-reported usage fields remain optional and adapter-dependent (`null` with `missing_turns` coverage whenever absent).
  - **Claude (`claude-agent-acp`)**: only confirmed `claude-agent-acp` / `claude-code-acp` `agentInfo` identifiers map to `adapter: "claude"` (bare `claude` or model names remain `unknown`). Validated on isolated deterministic fixtures for observed tokens (`inputTokens`, `outputTokens`, `cachedReadTokens`, `cachedWriteTokens`), session cost deltas, and explicit `null`/`missing_turns` when fields or cost are omitted; live `claude-agent-acp` execution and real-credential usage reporting remain for separate owner verification.

## Review-Round Telemetry and ACP Intervals (`stats reviews`)

`Store.RequestReviewsMetrics` (`GET /v1/stats/requests/{request}/reviews`, `artelctl stats reviews --request REQUEST_UUID`) joins `request_reviews` + schema v21 `request_review_metrics` (for `review_flow_v1` / legacy requests) or `card_reviews` (for `task_result_v1` requests, including `card_id`, `result_version`, and persisted per-round telemetry), and `acp_turns` inside one `ReadOnly` SQLite transaction at a single server-captured `window.as_of`:

- **Strict separation of `revmux` vs ACP**:
  - `revmux` (`RequestReviewRevmuxSummary`) and `rounds[]` (`RequestReviewRoundMetrics`) report per-round canonical Artel identity (`review_id`, optional `card_id` and `result_version` on `task_result_v1`, `round`, `cycle`, `revmux_task`, `revmux_run`, `base_revision`, `head_revision`, `retry_of`, `profile`), outcome (`state`, `exit_code`, nullable `gate_passed`, nullable `gating_count`, nullable `degraded`, nullable aggregated `sources`: `{expected, reported, degraded_count}` without raw degraded source strings), daemon timing (`created_at`, `started_at`, `finished_at`, `queue_wait_ms`, nullable `daemon_duration_ms`), and whole-run `revmux` telemetry (`status`: `complete` | `partial` | `unavailable` | `unknown`, `source`: `none` | `report` | `manifest` | `report_and_manifest`, nullable `duration_ms`, nullable `tokens`, `revmux_started_at`, `revmux_finished_at`, `recorded_at`). Stage and per-agent token breakdowns are never re-summed.
  - `revmux.duration_ms`, `revmux.tokens`, and `revmux.daemon_duration_ms` use `RevmuxCounter` (`{total, overflow, reported_rounds, missing_rounds, total_rounds}`), matching `UsageCounter` semantics: `total` is `null` when `reported_rounds == 0` or `overflow == true`, whereas an explicit `0` reported by `revmux` increments `reported_rounds` and sums as `0`.
  - Unknown vs incomplete vs zero across states: legacy pre-v21 rounds, pre-v0.9.4 `card_reviews` without persisted telemetry, active `pending`/`running` rounds, and restart-`interrupted` rounds report `revmux.status: "unknown"` with `duration_ms: null` and `tokens: null`; pre-execution failures or missing/defective telemetry report `status: "unavailable"`; single-field or degraded/drift telemetry reports `status: "partial"`. For `pending`, `running`, `error`, and `interrupted` rounds, `gate_passed` and `gating_count` are `null` (never synthesized as `0` blocking findings); for `interrupted`, `daemon_duration_ms` is `null` (never treating restart reconciliation time as run duration).
- **Non-overlapping `[from, to)` ACP timeline partition (`acp.intervals` and `acp.totals`)**:
  - `acp.intervals` partitions `(-∞, as_of]` into contiguous, explainable half-open `[from, to)` slices using Artel daemon round boundaries (`started_at`, `finished_at`):
    - `before_first_review`: primary work before the first round executes (or all work up to `as_of` when 0 rounds exist or all rounds are still `pending`).
    - `during_review`: execution window `[started_at, finished_at)` (or `[started_at, as_of]` while `running`). On `task_result_v1` requests where concurrent cards run overlapping reviews, overlapping/nested spans merge into one disjoint `during_review` window listing all participating `review_ids` (with `review_id: null` and `round: null` whenever `len(review_ids) > 1`), and a `pending` card review never halts partitioning of sibling started card reviews. Pre-execution `error` rounds (`started_at == null`) split at `finished_at` without emitting a `during_review` slice.
    - `between_reviews`: work between merged review execution spans (or between the last finished span and `as_of` while a later round is still `pending`).
    - `after_last_review`: work after the last finished round up to `as_of`.
  - Each interval reports `effort` (`RoleEffortSummary`: `total`, `coordinator`, `developer`), `reliability`, and `usage` using the exact same `[from, to)` rules as `RequestMetrics`: active durations clip to each overlapping interval, while `claimed_turns`, `reliability`, and `usage` attribute strictly once by `claimed_at`. Because `after_last_review` is labeled factually and split by role, post-pass close overhead is never misattributed to developer rework.
  - **Privacy**: never includes goal text, card titles, channel dialogue, review finding bodies/fixes, verification prose, raw degraded source strings, prompts, secrets, `scope_path`, or worktree paths.

## Schema v11–v41 and Known Limitations

- Schema v11 (`internal/store/metrics_schema.sql`) adds three internal columns without altering `/acp/v1/requests` wire JSON:
  - `work_requests.started_at` (set on `start`)
  - `request_cards.created_at` (set on `add-card`)
  - `request_channel.released_block` (set on owner unblock recovery; backfilled from v10 `acp_turns.unblocked_at` during migration)
- Schema v17 (`migrateACPRecovery` in `internal/store/acp.go`) adds bounded pre-prompt retry state (`acp_assignments.setup_retry_count`, `acp_assignments.setup_retry_after_ms`) and durable recovery attribution (`acp_turns.recovery_mode`, backfilling historical `automatic_restart_requeue` and `owner_unblock` rows).
- Schema v18 adds block reaction bindings, reactions and analysis attempts. A transient setup retry does not create a block reaction.
- Schema v21 (`internal/store/request_review_metrics_schema.sql`) adds `request_review_metrics`, storing verified whole-run `revmux` telemetry bound to `(review_id, request_id, round, cycle, revmux_task, revmux_run, base_revision, head_revision)` atomically on round completion; pre-v21 rounds without a row surface `status: "unknown"` and `null` counters.
- Schema v22 (`migrateACPModelOptionRecovery` in `internal/store/acp.go`) adds `acp_assignments.setup_missing_model_retries` and extends `acp_turns.recovery_mode` with `'automatic_setup_missing_model_retry'` to enforce at most 1 fresh-session (`session/new`) continuation retry within the shared setup retry budget when valid non-empty `configOptions` omit the model option before model selection, keeping it durably distinguishable in diagnostics (`failure_kind = 'config'`, `recovery_mode = 'automatic_setup_missing_model_retry'`) from `EX_TEMPFAIL` during `session/set_config_option` (`recovery_mode = 'automatic_setup_retry'`).
- Schema v23 (`internal/store/request_external_completions_schema.sql`) adds `request_external_completions` (`request_id PRIMARY KEY REFERENCES work_requests(id)`), storing at most one owner-recorded external completion attestation (`claimed_revision`, `claimed_assistance_source`, `recorded_at`, `recorded_by_credential`) surfaced as nullable `external_completion` on `RequestMetricsReport` without altering lifecycle state, blocks, or existing metrics.
- Schema v24 (`migrateACPClaudeAdapter` in `internal/store/acp.go`) extends `acp_turns.adapter` with `'claude'` (upgrading existing pre-v24 tables in place while preserving existing rows) for confirmed `claude-agent-acp` adapter identifiers.
- Schema v25 (`migrateRequestTransitionDependsOn`) preserves prior `depends_on` lists across `approve-card` transitions for accurate interval dependency-wait metrics; v26–v28 and v30–v31 retain the historical migration chain (`epic_channel`, `request_plans`, `epic_goals`, `background_operations`, `epic_research_attempts`); v29 (`migrateExternalRequestClosure`) adds `closed_external` request closure (`external_closed_at` in metrics is derived from `work_requests.record` → `external_closure.closed_at`, not a SQLite column); v32 (`migrateACPActivity`) adds confirmed `activity_kind`, `activity_status`, and `activity_observed_at` columns to `acp_turns`; v33 (`migrateProjectACPBindings`) adds durable `project_acp_bindings`; v34 reserves version 34 (`migrateReservedV34`).
- Schema v35 (`migrateLegacyEpicRemoval` in `internal/store/legacy_epic_migrations.go`) enforces a strict fail-closed compatibility gate (`ErrIncompatibleLegacyEpicData`) inside the migration transaction and on every v35+ open before recovery or scheduling: it verifies all 14 real tables (rejecting missing or view-substituted tables) and rejects any `epic_goal_requests`, `epic_research_attempts`, `background_operations.kind='epic_research'`, `epic_work`, `result.epic_goal_version`, `request_plan_versions.record.epic_goal_version`, dangling `approved_goal_*`/`submitted_goal_*` bindings on `acp_assignments`/`acp_turns`/`request_cards`/`request_reviews`, non-empty/malformed `$.requests` in goal snapshots, pre-existing `legacy_request_epic_keys` before v35, or damaged JSON. Eligible unlinked v34 databases archive `(request_id, project_id, epic_key)` once into `legacy_request_epic_keys` and preserve byte-exact legacy `WorkRequestReceipt` replay; pilot databases that used epic goals or epic research require starting from a fresh database on upgrade.
- Schema v36 (`migrateReviewFlowV36` in `internal/store/store.go`) advances `PRAGMA user_version` to 36 inside the same migration transaction immediately after `migrateLegacyEpicRemoval`, without adding tables, resetting clean v35 databases, or rewriting v35 records. Pre-v36 binaries fail closed against a v36 database before recovery or scheduling (rollback requires restoring a pre-upgrade backup with the matching older binaries), while legacy requests (`protocol_version` omitted) keep their pre-v0.3.0 semantics and metrics calculation intact.
- Schema v37 (`migrateFlowV37`) adds the additive flow tables described under [Flow Units, Delivery Boundaries, and Wait Tracking](#flow-units-delivery-boundaries-and-wait-tracking-stats-flow-schema-v37) without historical backfill.
- Schema v38 (`migrateACPHandoffV38` in `internal/store/acp_handoff.go`, additive after `migrateFlowV37`) adds `acp_claim_receipts`, `acp_turn_starts`, and `acp_handoff_fact_messages` for claim-scoped mutation receipt links, verified turn start snapshots, and server-side handoff fact markers. Historical rows are not reconstructed or marked (no backfill). Pre-v38 binaries fail closed on v38 databases before recovery or scheduling; rollback requires restoring a pre-upgrade backup of `--data-dir` (and `--token-file`) together with matching pre-v38 binaries. `reliability.handoff_fact_messages` reads this additive table through the turn claim and does not add any new route or CLI command.
- Schema v39 (`migrateAcceptanceChecksV39`) adds `request_acceptance_criteria`, `request_acceptance_runs`, `request_acceptance_waivers`, and `request_acceptance_block_resolutions` and performs an FK-safe rebuild of `block_reactions` (`block_source = 'acceptance_check'`), surfaced in `live.blocked` (`acceptance_check_*`) and `stats flow` intervention/block accounting without historical backfill.
- Schema v40 (`migrateContinuationsAndCleanupV40`) adds `request_continuations`, `worktree_cleanup_receipts`, and `worktree_cleanup_intents` and performs an FK-safe rebuild of `request_workspaces` for `cleaning`/`cleaned` states without altering existing metric projections.
- Schema v41 (`migrateRequestPlanApprovalV41`) adds `request_plan_proposals` and `request_research_attempts`, rebuilds `request_events` in place (preserving `seq` and `sqlite_sequence`) for `plan_*` events, and indexes `'rejected'` in `work_requests_done_row`. Plan-rejected requests (`state: "rejected"`) exit open queues, backlog, and live waits at `plan_approval.rejected_at`, never count as `completed_requests`, and atomically cancel any linked open `flow_unit` on that latest attempt.
- Pre-v11 legacy rows retain `NULL` for missing `started_at`/`created_at`; projections never synthesize missing timestamps and instead surface explicit unknown coverage counts.
- **Live-only assignment history**: `acp_assignments` stores current assignment state only, so historical queued-for-slot snapshots at arbitrary past timestamps are not available.

## Owner HTTP API and Authentication

All five read-only metrics endpoints are mounted strictly under the owner-only `/v1/` prefix and validated against [`api/openapi.yaml`](../api/openapi.yaml):

| Method & Path | Query Parameters | Report Schema |
| --- | --- | --- |
| `GET /v1/stats/projects/{project}` | `from`, `to` | `ProjectMetricsReport` |
| `GET /v1/stats/requests/{request}` | `from`, `to` | `RequestMetricsReport` |
| `GET /v1/stats/requests/{request}/reviews` | *(none)* | `RequestReviewsMetricsReport` |
| `GET /v1/stats/tasks/{card}` | `request_id`, `from`, `to` | `CardMetricsReport` |
| `GET /v1/stats/agents` | `project_id`, `request_id`, `card_id`, `role`, `adapter`, `profile_key`, `model`, `from`, `to` | `AgentMetricsReport` |

- **Owner authentication only**: `api.Protect` enforces `Authorization: Bearer <owner-token>`. Missing/wrong credentials, scoped ACP request assignment credentials (with or without `X-Artel-Participant`), observer credentials, and delivery credentials all receive HTTP `401`.
- **Window parameters (`from`, `to`) and `as_of`**: `from` and `to` accept optional RFC3339 timestamps with optional fractional seconds and timezone offsets (`Z` or `±HH:MM`, URL-encoded when `+` is used). `to` must be strictly after `from` when both are supplied. Client `as_of` query parameters are rejected (`400`); `window.as_of` is captured server-side inside the `ReadOnly` SQLite transaction after acquiring the database connection and establishing its snapshot, because `acp_assignments` stores current scheduling state only.
- **Strict query validation**: unknown, empty, duplicate, or semicolon-delimited query parameters and invalid UUIDs/tokens return HTTP `400`. Missing projects, requests, cards, or mismatched `request_id`/`project_id`/`card_id` scopes return HTTP `404`.

## `artelctl stats` CLI Reference and Examples

```sh
artelctl stats project --project PROJECT_UUID [--from RFC3339] [--to RFC3339] [--json] --endpoint URL --token-file PATH
artelctl stats request --request REQUEST_UUID [--from RFC3339] [--to RFC3339] [--format json|text] [--json] --endpoint URL --token-file PATH
artelctl stats reviews --request REQUEST_UUID [--json] --endpoint URL --token-file PATH
artelctl stats task    --card CARD_UUID [--request REQUEST_UUID] [--from RFC3339] [--to RFC3339] [--json] --endpoint URL --token-file PATH
artelctl stats agents  [--project UUID] [--request UUID] [--card UUID] [--role coordinator|developer] [--adapter codex|agy|pi|claude|unknown] [--profile KEY|unknown] [--model MODEL|unknown] [--from RFC3339] [--to RFC3339] [--json] --endpoint URL --token-file PATH
```

- **`--card` mapping**: `artelctl stats task` (and `stats agents --card`) selects an **autonomous work request card** by its card UUID, matching `artelctl requests card --card`. It does not read manual queue tasks.
- **`--profile` (`profile_key`)**: filters `stats agents` by the exact opaque `profile_key` returned inside an `AgentGroupKey` (`groups[].key.profile_key`) or `unknown` for turns with NULL `profile_key`, with no profile lookup required. Because `profile_key` is derived from the configured profile and the registered project root rather than per-request worktree paths, role/profile aggregates remain unsplit across autonomous requests in the same project.
- **Owner credential & JSON default**: JSON output is the default (`--json` is accepted). `stats request` also supports `--format text` (cannot be combined with `--json`) to render request status, active blocks, core metrics, and the separate `external_completion` section in terminal-safe text. `artelctl stats` reads only the private owner token (`--token-file` or the default XDG owner token path), ignores `ARTEL_REQUEST_CREDENTIAL_FILE`, and rejects `--agent-file`. Exit codes: `0` success, `1` credential/transport/HTTP/response error, `2` flag or validation error.

### Isolated Shell Examples

Using the isolated daemon variables from [Developing Artel](development.md#isolated-cli-example) (`$ARTELCTL`, `$ARTEL_ENDPOINT`, `$ARTEL_TOKEN`) and UUIDs from `artelctl requests`:

```sh
# 1. Live project monitoring + current backlog/effort/usage
"$ARTELCTL" stats project --project "$PROJECT" --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN"

# 2. Historical half-open period [from, to) for a project (live section still reflects server as_of)
"$ARTELCTL" stats project --project "$PROJECT" \
  --from 2026-12-12T09:00:00Z --to 2026-12-12T10:00:00.500Z \
  --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN"

# 3. Single request (including per-card summaries, waits, autonomy, usage, and optional external_completion)
"$ARTELCTL" stats request --request "$REQUEST" --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN"
"$ARTELCTL" stats request --request "$REQUEST" --format text --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN"

# 4. Per-round revmux telemetry and non-overlapping ACP intervals for one request
"$ARTELCTL" stats reviews --request "$REQUEST" --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN"

# 5. Single autonomous work request card (developer effort only; coordinator turns stay at request scope)
"$ARTELCTL" stats task --card "$CARD" --request "$REQUEST" --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN"

# 6. Grouped agent slice filtered before aggregation by role, adapter, exact profile_key, and model
"$ARTELCTL" stats agents --project "$PROJECT" --role coordinator --adapter codex \
  --profile "$PROFILE_KEY" --model gpt-6.2-astra \
  --endpoint "$ARTEL_ENDPOINT" --token-file "$ARTEL_TOKEN"
```

### Compact JSON Semantics Examples

Live monitoring with active work, an eligible queued slot, an unanswered owner decision, and a blocked turn (`live`):

```json
{
  "window": {"as_of": "2026-12-12T10:05:00Z", "from": null, "to": null},
  "live": {
    "counts": {
      "running_assignments": 1,
      "queued_assignments": 1,
      "blocked_assignments": 1,
      "blocked_requests": 1,
      "waiting_for_owner_decisions": 1,
      "waiting_for_owner_requests": 1,
      "dependency_waiting_cards": 1,
      "open_requests": {"total": 4, "todo": 1, "in_progress": 3, "unknown_state": 0},
      "open_cards": {"total": 2, "by_stage": {"planned": 1, "development": 1, "review": 0, "testing": 0, "pull_request": 0, "release": 0}, "unknown_created_at_cards": 0, "unknown_existence_cards": 0}
    },
    "running": [{"project_id": "...", "request_id": "...", "card_id": "...", "participant": "...", "role": "developer", "request_state": "in_progress", "card_stage": "development", "turn_phase": "running", "claim_id": "...", "adapter": "agy", "adapter_version": "1.5.28", "profile_key": "...", "configured_model": "gemini-pro-orchestrator-neon", "configured_level_id": null, "configured_level_value": null, "claimed_at": "2026-12-12T10:04:50Z", "prompt_started_at": "2026-12-12T10:04:51Z", "elapsed_ms": 10000, "setup_elapsed_ms": 1000, "prompt_elapsed_ms": 9000}],
    "queued": [{"project_id": "...", "request_id": "...", "card_id": null, "participant": "coordinator", "role": "coordinator", "request_state": "todo", "card_stage": null, "queue_reason": "ready_for_slot", "queued_since": "2026-12-12T10:04:55Z", "elapsed_ms": 5000, "retry_after": null, "setup_retry_count": 0}],
    "waiting_for_owner": [{"project_id": "...", "request_id": "...", "decision_id": "...", "author": "coordinator", "created_at": "2026-12-12T10:04:30Z", "elapsed_ms": 30000, "blocker_kind": "owner_decision"}],
    "blocked": [{"project_id": "...", "request_id": "...", "card_id": null, "participant": "coordinator", "role": "coordinator", "request_state": "todo", "card_stage": null, "blocked_since": "2026-12-12T10:03:00Z", "elapsed_ms": 120000, "blocker": {"kind": "timeout", "outcome": "timeout", "failure_kind": "timeout", "stop_reason": null, "turn_phase": "running", "adapter": "codex", "profile_key": "...", "configured_model": "gpt-6.2-astra"}}],
    "dependency_waiting": [{"project_id": "...", "request_id": "...", "card_id": "...", "stage": "planned", "unfinished_dependencies": ["..."], "created_at": "2026-12-12T10:04:00Z", "elapsed_ms": 60000, "blocker_kind": "unfinished_dependencies"}]
  }
}
```

Nullable usage counters, explicit zero vs missing data, overflow signaling, and per-currency cost (`usage`):

```json
{
  "acp_turns": 7,
  "model_calls": {"total": 5, "overflow": false, "reported_turns": 4, "missing_turns": 3, "total_turns": 7},
  "input_tokens": {"total": 750, "overflow": false, "reported_turns": 7, "missing_turns": 0, "total_turns": 7},
  "output_tokens": {"total": 185, "overflow": false, "reported_turns": 7, "missing_turns": 0, "total_turns": 7},
  "cached_read_tokens": {"total": 0, "overflow": false, "reported_turns": 1, "missing_turns": 6, "total_turns": 7},
  "cached_write_tokens": {"total": null, "overflow": false, "reported_turns": 0, "missing_turns": 7, "total_turns": 7},
  "thought_tokens": {"total": 20, "overflow": false, "reported_turns": 1, "missing_turns": 6, "total_turns": 7},
  "total_tokens": {"total": null, "overflow": true, "reported_turns": 2, "missing_turns": 5, "total_turns": 7},
  "cost": {
    "by_currency": [
      {"currency": "EUR", "total": 0.05, "overflow": false, "reported_turns": 1},
      {"currency": "USD", "total": 0.50, "overflow": false, "reported_turns": 4}
    ],
    "reported_turns": 5,
    "missing_turns": 2,
    "total_turns": 7
  }
}
```

Key JSON invariants:
- `cached_read_tokens.total == 0` with `reported_turns == 1` indicates an adapter explicitly reported `0`, whereas `cached_write_tokens.total == null` with `reported_turns == 0` means no adapter reported that field.
- `total_tokens.total == null` with `overflow == true` signals the reported sum exceeded signed 64-bit integer range (or `+Inf`/`NaN` for `CurrencyCost`) while retaining exact coverage counts.
- In periods ending at or before creation (`to <= created_at` or `as_of < created_at`), `RequestFlow` returns `state: "not_created"` with `lead_time_ms: null`, `open_elapsed_ms: null`, `queue_time_total_ms: null`, and `queue_time_in_period_ms: 0`, whereas `CardFlow` returns `state: "not_created"` with `queue_time_in_period` and `dependency_wait_in_period` zeroed:

```json
{
  "state": "not_created",
  "depends_on": [],
  "created_at": "2026-12-12T10:01:02Z",
  "completed_at": null,
  "lead_time_ms": null,
  "open_elapsed_ms": null,
  "queue_time_in_period": {"total_ms": 0, "known_cards": 0, "unknown_cards": 0},
  "dependency_wait_in_period": {"total_ms": 0, "known_cards": 0, "unknown_cards": 0}
}
```

Per-decision delivery confirmation and post-confirmation response latency (`decision_delivery` on `ProjectMetricsReport` and `RequestMetricsReport`):

```json
{
  "total_decisions": 4,
  "confirmed_decisions": 2,
  "unconfirmed_decisions": 2,
  "queued_unconfirmed": 1,
  "pending": 0,
  "delivering": 0,
  "unknown_outcome": 0,
  "answered_before_confirmation": 1,
  "unbound": 0,
  "dismissed_or_superseded": 0,
  "time_to_confirmation": {"total_count": 4, "known_count": 2, "unknown_count": 2, "total_ms": 1500, "avg_ms": 750.0, "min_ms": 500, "max_ms": 1000},
  "confirmation_to_answer": {"total_count": 3, "known_count": 2, "unknown_count": 1, "total_ms": 6000, "avg_ms": 3000.0, "min_ms": 2000, "max_ms": 4000}
}
```

Separate external completion attestation (`external_completion` on `RequestMetricsReport`; `null` when not recorded):

```json
{
  "request_id": "...",
  "claimed": {
    "revision": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
    "assistance_source": "initiator_agent"
  },
  "observed": {
    "recorded_at": "2026-12-16T18:50:00Z",
    "recorded_by_credential": "owner"
  }
}
```

Per-round `revmux` telemetry alongside non-overlapping `[from, to)` ACP intervals (`artelctl stats reviews --request "$REQUEST"`):

```json
{
  "project_id": "...",
  "request_id": "...",
  "request_state": "done",
  "review_required": true,
  "window": {"as_of": "2026-12-15T12:10:00Z", "from": null, "to": null},
  "revmux": {
    "total_rounds": 2,
    "active_rounds": 0,
    "by_state": {"pending": 0, "running": 0, "passed": 1, "failed": 1, "degraded": 0, "error": 0, "interrupted": 0},
    "by_telemetry_status": {"complete": 2, "partial": 0, "unavailable": 0, "unknown": 0},
    "duration_ms": {"total": 6400, "overflow": false, "reported_rounds": 2, "missing_rounds": 0, "total_rounds": 2},
    "tokens": {"total": 18500, "overflow": false, "reported_rounds": 2, "missing_rounds": 0, "total_rounds": 2},
    "daemon_duration_ms": {"total": 6600, "overflow": false, "reported_rounds": 2, "missing_rounds": 0, "total_rounds": 2}
  },
  "rounds": [
    {
      "review_id": "...", "round": 1, "cycle": 1, "revmux_task": "artel-...", "revmux_run": "01-initial",
      "base_revision": "...", "head_revision": "...", "retry_of": null, "profile": "hybrid",
      "state": "failed", "exit_code": 1, "gate_passed": false, "gating_count": 1, "degraded": false,
      "sources": {"expected": 2, "reported": 2, "degraded_count": 0},
      "created_at": "2026-12-15T12:00:00Z", "started_at": "2026-12-15T12:00:00.1Z", "finished_at": "2026-12-15T12:00:04.3Z",
      "queue_wait_ms": 100, "daemon_duration_ms": 4200,
      "revmux": {"status": "complete", "source": "report", "duration_ms": 4100, "tokens": 12000, "revmux_started_at": "2026-12-15T12:00:00Z", "revmux_finished_at": "2026-12-15T12:00:04.1Z", "recorded_at": "2026-12-15T12:00:04.3Z"}
    },
    {
      "review_id": "...", "round": 2, "cycle": 1, "revmux_task": "artel-...", "revmux_run": "02-after-fix",
      "base_revision": "...", "head_revision": "...", "retry_of": null, "profile": "hybrid-final",
      "state": "passed", "exit_code": 0, "gate_passed": true, "gating_count": 0, "degraded": false,
      "sources": {"expected": 2, "reported": 2, "degraded_count": 0},
      "created_at": "2026-12-15T12:05:00Z", "started_at": "2026-12-15T12:05:00.1Z", "finished_at": "2026-12-15T12:05:02.5Z",
      "queue_wait_ms": 100, "daemon_duration_ms": 2400,
      "revmux": {"status": "complete", "source": "manifest", "duration_ms": 2300, "tokens": 6500, "revmux_started_at": "2026-12-15T12:05:00Z", "revmux_finished_at": "2026-12-15T12:05:02.3Z", "recorded_at": "2026-12-15T12:05:02.5Z"}
    }
  ],
  "acp": {
    "totals": {"effort": {"...": "..."}, "reliability": {"...": "..."}, "usage": {"...": "..."}},
    "intervals": [
      {"kind": "before_first_review", "window": {"as_of": "...", "from": null, "to": "2026-12-15T12:00:00.1Z"}, "round": null, "review_id": null, "after_round": null, "after_review_id": null, "before_round": 1, "before_review_id": "...", "effort": {"...": "..."}, "reliability": {"...": "..."}, "usage": {"...": "..."}},
      {"kind": "during_review", "window": {"as_of": "...", "from": "2026-12-15T12:00:00.1Z", "to": "2026-12-15T12:00:04.3Z"}, "round": 1, "review_id": "...", "after_round": null, "after_review_id": null, "before_round": null, "before_review_id": null, "effort": {"...": "..."}, "reliability": {"...": "..."}, "usage": {"...": "..."}},
      {"kind": "between_reviews", "window": {"as_of": "...", "from": "2026-12-15T12:00:04.3Z", "to": "2026-12-15T12:05:00.1Z"}, "round": null, "review_id": null, "after_round": 1, "after_review_id": "...", "before_round": 2, "before_review_id": "...", "effort": {"...": "..."}, "reliability": {"...": "..."}, "usage": {"...": "..."}},
      {"kind": "during_review", "window": {"as_of": "...", "from": "2026-12-15T12:05:00.1Z", "to": "2026-12-15T12:05:02.5Z"}, "round": 2, "review_id": "...", "after_round": null, "after_review_id": null, "before_round": null, "before_review_id": null, "effort": {"...": "..."}, "reliability": {"...": "..."}, "usage": {"...": "..."}},
      {"kind": "after_last_review", "window": {"as_of": "...", "from": "2026-12-15T12:05:02.5Z", "to": null}, "round": null, "review_id": null, "after_round": 2, "after_review_id": "...", "before_round": null, "before_review_id": null, "effort": {"...": "..."}, "reliability": {"...": "..."}, "usage": {"...": "..."}}
    ]
  }
}
```

## Isolated Verification Scenario

Run the isolated end-to-end owner CLI scenario to verify live work (`running`, `queued`, `waiting_for_owner`), completed work with review returns and partial usage/cost deltas, mandatory `revmux` review-round metrics (`major -> rework -> pass` read with one `artelctl stats reviews` command, repeated reads, artifact deletion + daemon restart durability, and strict separation of `revmux` vs ACP counters), 100% missing usage (`null`, never zero), `stats agents` `--profile` filtering, historical `[from, to)` windows, and strict owner auth:

```sh
make test-stats-e2e
# Or after `make build`:
python3 -B tests/e2e/stats_acceptance.py
```

To verify `decision_delivery` confirmation/answer latencies alongside unchanged `waits.owner_decision_wait_ms` across SSE notifications, retries, restart recovery, and answered-before-delivery decisions:

```sh
make test-notifications-e2e
# Or after `make build`:
python3 -B tests/e2e/notifications_acceptance.py
```

## Offline Efficiency Analysis (`artel-efficiency`)

Historical note: the standalone offline `artel-efficiency` CLI was removed after the v0.8 private pilot (see [Offline agent efficiency analysis (Epic 12)](development.md#offline-agent-efficiency-analysis-epic-12) and the [Epic 12 pilot report](experiments/agent-efficiency/README.md)); live and historical metrics remain served directly by `artelctl stats project|flow|request|reviews|task|agents`. The section below documents the historical model-attribution semantics referenced by completed pilot reports.

### Model Spend and Request Outcomes

Section 5 of the report («Расход и результаты моделей по ролям», rendered in `text`, `markdown` and `json`) compares model groups inside one role. A group is one `(role, adapter, profile_key, configured_model, configured_level)` key of the saved `agents` sections. For each group it shows the number of unique requests, the token counters with their coverage, the active time, the cost and the observed results of those same requests. It is not a rating of models: groups are listed in a fixed order, never sorted by tokens.

**How a group is linked to requests**

- A `stats request` report ties its groups to its request. Two or more exports of one request are reconciled first (the latest snapshot, or merged disjoint windows), so the request is counted once however many times it was saved. Windows of one request are still one request.
- `stats task` reports tie developer groups to a request through the exported cards (`linkage: "stats_task"`). Cards alone do not show the state, owner help or failures of the whole request: those results stay unavailable. They never account for every turn of the request.
- A `stats project` or standalone `stats agents` report carries no request identity. Its groups get `models[].requests.known: false` and no results; the report lists this under attribution gaps.
- Summary tables (`.psv`) carry no `agents` section and produce no model groups.
- The groups of a request may account for only some of its turns: a report that lists one group for two turns, or a window saved without `agents`. `requests[].models_cover_turns` says whether the turn counts of the groups add up to the ACP turns of the request. Where they do not, a role that shows one group is not called single, because a model the export does not show may have run in it.

**Request results belong to the request**

- `models[].requests` counts a result for every group that ran in the request. Results are never divided between groups or roles, so the sums of several groups of one role overlap and must not be added.
- `requests[].models[]` lists the groups of each request with their own spend. `shared_role: true` marks a role that ran more than one group there, and `requests[].model_attribution` is `single_model_per_role` (every role shows one group and the groups cover every turn), `shared_role` (a role ran several groups), `incomplete_coverage` (each role shows one group, but the groups do not cover every turn) or `no_model_data`. When a role changed models within a request, the result of that request belongs to neither model alone.
- On the group, `models[].requests.count`, `shared_role_requests`, `exclusive_role_requests`, `incomplete_coverage_requests` and `attribution` say for how many of its requests this holds; `linkage` names the report that tied the group to them (`stats_request`, `stats_task`, `mixed` or `scope`). The three counts add up to `count`. `shared_role_requests` keep the joint participation the saved groups show, whether or not they cover every turn. A request where the group was the only one seen in its role counts as `exclusive_role_requests` only when the groups cover every turn, and as `incomplete_coverage_requests` otherwise. `attribution` is `exclusive` (every request: one group per role, every turn covered), `shared_role` (every request: the role ran several groups), `incomplete` (no request proves the group alone, and in at least one the groups do not cover every turn), `mixed` (some requests exclusive, others not) or `unavailable` (no request identity).
- A result of a request is also not a result of one role: the coordinator and the developer of the same request share it.

**Each result keeps its own availability**

Paths in the second column are relative to `models[]` unless they start with `requests[]`.

| Result | JSON | Read as |
| --- | --- | --- |
| Artel state | `requests.state_known_requests`, `closed_requests`, `blocked_requests`, `other_requests`, `requests[].state_known`, `requests[].snapshot_outcome` | Read from `snapshot_outcome`, the state of the exported fields of the selected snapshot, never from an `outcome` annotation of a bundle manifest (which stays with `requests[].outcome` and the request totals). Known only where the selected snapshot exported `flow.state` and, for an open request, `live.counts.blocked_requests`, because without the count an open request cannot be told from a blocked one. A window that ended in the past needs only `flow.state`. A saved `unknown_state` counts as not exported. Requests without a known state count in `requests.count` but in none of the three. |
| Final review in the first round | `requests[].reviews.first_round`, `requests.final_review_first_round` | `passed`: round 1 passed. `not_passed`: round 1 failed with blocking findings. `no_verdict`: round 1 was degraded, errored or interrupted; its retry is not code rework. `running`: round 1 is pending or running. A round 1 that was saved counts this way even when the rest of the history is incomplete. `none`: the complete history has no rounds, and only then. `unknown`: no round 1 was saved, because there is no history or the saved one has a gap where round 1 would be. |
| Review rounds, card returns | `requests.revmux_rounds`, `requests.card_returns` | `known_requests`, `total` (`null` when known for none) and `complete` (known with a complete history for every linked request). |
| Owner help | `requests.owner_help`, `requests[].owner_help_known` | Answered owner decisions and owner-authored channel messages of `autonomy`, per request where every merged window exported `owner_decisions_answered`, `owner_messages` and `confirmed_operational_recoveries`. `helped_requests: 0` is a recorded absence. No recorded help does not prove that no human took part. |
| Blocks and failures | `requests.blocks_failures`, `requests[].blocks_failures_known`, `models[].reliability_exported` | Request level: requests and turns of any role with a blocked turn or a request blocked at the snapshot (`blocked_*`), and with stalled, failed-start, timed-out or interrupted turns (`failed_*`), per request where every merged window exported `blocked_turns`, `failed_starts`, `stalled_turns`, `timeouts` and `interruptions` with a `total_turns` equal to the turns of its `usage`. The same counters of the group's own turns stay in `reliability` and are measurements (`reliability_exported: true`) only where every merged group exported them with a `total_turns` equal to the turns of the group; `text` and `markdown` show them on that evidence alone, also where the request level is unknown. |

**A field the report leaves out is not a zero**

A saved report may omit a section or a single counter, for example an older or partial export. The loader still accepts it. It records what the report carried, and the analysis keeps that record when it merges windows of one request:

- A result is known for a request only where its source fields were exported: `flow.state` and `live.counts.blocked_requests` for the state, `owner_decisions_answered`, `owner_messages` and `confirmed_operational_recoveries` for owner help, `blocked_turns`, `failed_starts`, `stalled_turns`, `timeouts`, `interruptions` and `total_turns` for blocks and failures. A missing, `null` or empty field counts as not exported. In `text` and `markdown` such a result reads «нет данных» when no linked request carries it, and its counts are followed by «известно по k из n запр.» when only some do. The block of a `stats request` in section 2 names what was not exported; cards and summaries never had these fields and are not told so.
- The state is read from the selected snapshot alone: the latest window that decides it. Owner help and the blocks and failures are summed over the windows, so for them a result is known only if every window exported its fields. A zero summed over a window that left them out is not a result.
- Every token counter and the cost are reconciled with the turns of their `usage` (`acp_turns`) when the report is loaded. For known coverage, the denominator is the largest of `acp_turns`, `total_turns` and `reported_turns + missing_turns`. A counter the report left out is missing on each of those turns (`total: null`, `reported_turns: 0`, `missing_turns` and `total_turns` equal to `acp_turns`). A turn that produced no value is missing even where the row counts it as reported. A counter that was reported on every turn gains no missing turns when only its `total_turns` was left out. An explicit value of `0` stays a measured `0`.
- If a row has a token value but omits `reported_turns`, the loader can recover the count only from explicit, consistent `total_turns` and `missing_turns`. Otherwise it retains the value with `coverage_unknown: true` («покр. неизв.»), including after merging. A consistent explicit `missing_turns` remains a lower bound, as do missing counts from other merged rows. A known gap in cache reads disables the cache ratio and remainder even if exact coverage is unknown. `avg_total_tokens_per_turn` is `null` when the coverage of `total_tokens` is unknown. A sparse cost summary can recover an omitted count from its explicit counts or from the sum of reported turn counts on currency rows with a value or overflow. A turn contributes to at most one currency; the money amounts are never summed across currencies.
- If a group has no `total_ms`, its turns count only as unknown durations, even if a sparse export states a positive `known_duration_turns`. The loader uses the largest available turn count from usage or effort (including window overlaps), without adding counts that can describe the same turns. It keeps unrelated fields such as `claimed_turns` and `setup_ms`. A duration known for only some turns says so in the text: «известно для k из n ходов».
- A group whose `effort` section states milliseconds without a count of known durations keeps them through the merges of model groups, an explicit `0` included. No count of turns is derived from them, and no count of another merged turn stands in for it: the count stays absent (`known_duration_turns: null`) through all later merges, whatever order they run in. `total_ms`, `setup_ms` and `prompt_ms` follow this rule each on its own: a missing measurement stays `null` until a report supplies milliseconds, and does not erase the supplied count for another measurement. Nothing is printed as coverage for such a duration, and where another merged turn had a duration of unknown length it reads «известно не для всех ходов» instead of a share. This holds for model groups only; the effort of a request or a role keeps its earlier rule and reads such milliseconds as zero once they are merged.
- Merging windows of one request discards the turn counts that say how many durations are unknown. The fact itself is kept in `effort.duration_incomplete` through that merge and any later one, also while no duration of the group is known yet (`total_ms: null`), because measured time may be merged in later. Sections 4 and 5 mark a summed duration «известно не для всех ходов» where the counts are gone. An effort that carries only turns of unknown duration still counts as activity, so a merge with the turns of another request derives no overlap-free time: `wall_clock_active_ms` stays `null`.

**Token counters and cost of a group**

- `models[].usage` holds the source counters, each with `reported_turns`, `missing_turns` and `total_turns`. A counter the adapter did not report is `total: null` with `reported_turns: 0`; an explicit `0` stays `0`. The text shows `неполн. k/n` for partial coverage and `нет данных` for no data.
- Artel stores `total_tokens` as the adapter reports it and different adapters compose it differently. `models[].total_composition` only compares the saved numbers: `equal_to_reported_sum` (the total equals the sum of the separately reported counters), `above_reported_sum`, `below_reported_sum` or `unknown`. It is an arithmetic observation and proves nothing about how the adapter defines its counters: an equality does not show that the counters are parts of the total, and an inequality does not show which counter overlaps or is missing. The comparison is made only where `total_tokens` and at least one other counter are known for every turn; a counter known for only some turns makes it `unknown`, and a counter reported on no turn is left out rather than read as zero.
- Two `derived` values compare the saved counters `cached_read_tokens` and `total_tokens` with each other, on totals, requests, roles, models, cards and slices. `cached_read_share_of_total` is their ratio `cached_read_tokens / total_tokens`. `non_cached_read_remainder` is their arithmetic difference `total_tokens - cached_read_tokens`. Both are computed under the same conditions: both totals are present and neither overflowed, `total_tokens` is reported on every turn, `cached_read_tokens` is accounted for the same number of turns with none missing, the total is above zero and cache reads do not exceed it.
- These two values are arithmetic on two saved counters. The difference is not uncached input, not new work and not cost, and the share is not a price: what the difference consists of is unknown unless the adapter reported it. `cached_read_coverage_known` is `true` only where the per-turn coverage of `cached_read_tokens` is known. It is `false` for aggregates whose per-turn coverage is unknown, which is the case for summary-table rows (`coverage_unknown` on the counter): the share and the difference then compare two aggregates that may be skewed if some turns did not report cache reads, and the text says so. Section 5 derives no token count of its own, computes no «uncached input» and never turns tokens into money. A cache-dominated total is shown as such: input, output, cache reads and cache writes stand next to it with their own coverage.
- Cost comes from `usage.cost.by_currency` alone, per currency, with the number of turns that reported it out of all turns of the group. Without cost data the report says so.

**Limits**

- Results come from the selected snapshot and windows of each request. A request whose later work was not exported keeps the state of its last export.
- Only section 5 and the fields listed above tell a left-out field from a measured zero for the state, owner help, blocks and failures. The other sections keep their earlier reading of a request: a `reliability` section that the report left out still reads as zeros there, for example in the `reliability` line of a role, and a request without an exported `flow.state` still counts under «прочие» (`other_requests`) in the request totals, like a request known only from its reviews.
- Section 5 knows the state only from exported fields (`snapshot_outcome`). An `outcome` annotation of a bundle manifest is shown in section 2 and counted in the request totals as before, but it does not reach section 5.
- `effort.wall_clock_active_ms` of a group is `null` when the group was merged from the reports of more than one request, because their overlap is not known, and also when one of the merged parts holds turns of unknown duration only. `effort.total_ms` remains the sum of the turn durations. The mark of an incomplete duration is printed for model groups only (sections 4 and 5); the `effort` figures of a request or a role keep their earlier form.
- The results of a request are counted for every group that ran in it, whatever part of the request it ran in. A model that joined after the first review round still has that failed round and the earlier returns counted, and `models_cover_turns` compares turn counts only: it does not say which turn ran when.
- `revmux` model usage is not part of these counters (see above), so a first-round pass or failure is a result of the request and not a spend of the reviewed models.

## Flow Units, Delivery Boundaries, and Wait Tracking (`stats flow`, schema v37)

`GET /v1/stats/projects/{project}/flow` (`artelctl stats flow --project UUID`) provides a dedicated, single-snapshot flow report separate from legacy `stats project|request|task|reviews|agents` (whose semantics and `flow.lead_time_ms` from request creation remain unchanged).

- **Flow unit and attempts:** Each `requests create` creates an independent `flow_unit` (`flow_unit_id` on `WorkRequest`, never keyed by `delivery_goal_id`). Continuing a terminal attempt (`done` awaiting target branch or `closed_external`) via `requests create --flow-previous-request UUID` attaches the new request to the same open unit without resetting commitment or age. Pre-v37 historical requests without a flow link stay unlinked (`unlinked_requests`, `--list unlinked`) and are never backfilled or rewritten.
- **Arrival, commitment, delivery boundary, and cancel:** Server creation time of attempt 1 is arrival (`arrived_at`, incoming, not WIP). The first successful `start` fixes commitment (`committed_at`) once in the same transaction; subsequent attempts never alter it. A unit's immutable boundary is either `local_acceptance` (default; atomic `local_close` delivery inside `close`) or `target_branch` (`--flow-target <branch>`; `close` leaves the unit in WIP as `awaiting_delivery` until explicit owner attestation via `artelctl flow confirm --unit ... --request ... --revision ... --delivered-at ... --target-branch ... --target-revision ...`). `close-external` ends an attempt without auto-delivering the unit; external delivery requires explicit `flow confirm` matching `ExternalClosure.Revision` (allowing delivery timestamps before midnight confirmed the next day without moving `ClosedAt`), or the owner may pass `--cancel-flow` (`cancel_flow: true`) on `close-external` to atomically cancel an open linked flow unit in the same transaction instead of leaving it in `awaiting_delivery` WIP. `artelctl flow cancel` cancels flow accounting only — it does not stop request execution, lift blocks, or remove open requests from the board.
- **Manual check tracking and responder attribution:** Built-in `revmux` rounds are read from `request_reviews`/`request_review_metrics` (`review_flow_v1`/legacy) and `card_reviews` (`task_result_v1`, with `card_id`, `result_version`, and merged non-overlapping intervals across concurrent cards). Internal acceptance check runs (`request_acceptance_runs` and `card_acceptance_runs`, cutoff-safe on `superseded_by`) report in `acceptance_checks_wait_ms` and `check_wait_ms` without contaminating `external_checks_wait_ms`. External checks (`pre_mr`, `ci`, `other`) are registered read/accounting-only via `artelctl flow check-start` and `check-finish` (unique per `(request, kind, attempt)`, never executing commands or waking agents; post-close CI in `target_branch` mode is observed up to delivery/cancel/next-attempt/cutoff). Optional `--responder-kind human|initiator_agent|unknown` on owner `requests answer` and `requests message` is stored as a caller declaration; an owner token alone never proves human participation and defaults to `unknown`.
- **Waits, calendar, and snapshot consistency:** Overlapping decision, block (`acp_turns` + participant-scoped `work_blocked` events resolved by owner release messages or durable `request_acceptance_block_resolutions`, ignoring participant-less `degraded` / rework events), review queue/run, internal acceptance checks, external checks, and delivery waits are merged via interval union (`mergeIntervals`/`unionDurationMS`) alongside active ACP overlap. Audited owner acceptance-check waivers and owner-initiated `run-checks` retries count as interventions with unknown responder (never `autonomous_accepted` and never fabricating `human`; coordinator-requested `run-checks` remain autonomous). Live flow unit `wait_reasons`, `required_action`, and `review_candidates[]` also surface active `card_review_repeat_stops` (`review_repeat_stop` → `review_repeat_clear`), active `review_pauses` (`review_paused` → `review_continue_or_resume`; `review_local_rework` → `review_rework_or_resume`, or `review_continue_or_close` when a candidate is ready; never projecting mutable pause rows backward before `updated_at`), and cutoff-safe active `review_candidate_ready` targets across multiple cards. Calendar buckets (`day` or Monday-anchored `week`, max 366 calendar days, default 28 days including today) use the project's immutable IANA timezone (`--flow-timezone`, default `UTC`, rejecting machine-local `Local`) and `AddDate` for DST accuracy. List pagination (`--list`, `--after`, `--limit <= 100`) and unit history (`--unit`) pin `--snapshot` (`snapshot_id` fingerprinting project facts including card reviews, acceptance-check runs, waivers, review pauses, repeat-stops, candidate-ready events, and block resolutions); mutations invalidate prior snapshots with `HTTP 409 stale_snapshot`. Two denominators are kept separate: autonomous acceptance over linked requests created in window, and external-assisted share over units delivered in window. Free-text questions, messages, rework/cancel reasons, and credentials are never emitted in flow reports.
