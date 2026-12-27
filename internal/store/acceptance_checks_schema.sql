-- Schema v39: structural pre-close acceptance check criteria, durable check
-- execution runs, and explicit owner-audited waivers. Additive without
-- historical backfill.

CREATE TABLE IF NOT EXISTS request_acceptance_criteria (
 request_id TEXT PRIMARY KEY REFERENCES work_requests(id),
 project_id TEXT NOT NULL REFERENCES projects(id),
 version INTEGER NOT NULL CHECK(version >= 1),
 criteria_json TEXT NOT NULL CHECK(json_valid(criteria_json)),
 created_at TEXT NOT NULL CHECK(length(created_at) > 0)
);
CREATE INDEX IF NOT EXISTS request_acceptance_criteria_project
 ON request_acceptance_criteria(project_id);

CREATE TABLE IF NOT EXISTS request_acceptance_runs (
 id TEXT PRIMARY KEY,
 request_id TEXT NOT NULL REFERENCES work_requests(id),
 project_id TEXT NOT NULL REFERENCES projects(id),
 run_group_id TEXT NOT NULL CHECK(length(run_group_id) > 0),
 attempt INTEGER NOT NULL CHECK(attempt >= 1),
 criteria_version INTEGER NOT NULL CHECK(criteria_version >= 1),
 check_id TEXT NOT NULL CHECK(length(check_id) > 0),
 kind TEXT NOT NULL CHECK(kind IN ('artifact','integration','browser')),
 source TEXT NOT NULL CHECK(source IN ('trusted_verifier')),
 profile TEXT NOT NULL CHECK(length(profile) > 0),
 revision TEXT NOT NULL CHECK(length(revision) IN (40, 64)),
 cards_json TEXT NOT NULL CHECK(json_valid(cards_json)),
 state TEXT NOT NULL CHECK(state IN ('queued','running','passed','failed','unavailable','timed_out','error','interrupted')),
 claim TEXT NOT NULL DEFAULT '',
 superseded_by TEXT NOT NULL DEFAULT '',
 record TEXT NOT NULL CHECK(json_valid(record))
);
CREATE UNIQUE INDEX IF NOT EXISTS request_acceptance_runs_attempt_check
 ON request_acceptance_runs(request_id, attempt, check_id);
CREATE UNIQUE INDEX IF NOT EXISTS request_acceptance_runs_one_running
 ON request_acceptance_runs(request_id) WHERE state='running';
CREATE INDEX IF NOT EXISTS request_acceptance_runs_request_attempt
 ON request_acceptance_runs(request_id, attempt DESC);
CREATE INDEX IF NOT EXISTS request_acceptance_runs_project_state
 ON request_acceptance_runs(project_id, state);

CREATE TABLE IF NOT EXISTS request_acceptance_waivers (
 id TEXT PRIMARY KEY,
 request_id TEXT NOT NULL REFERENCES work_requests(id),
 project_id TEXT NOT NULL REFERENCES projects(id),
 criteria_version INTEGER NOT NULL CHECK(criteria_version >= 1),
 check_id TEXT NOT NULL CHECK(length(check_id) > 0),
 revision TEXT NOT NULL CHECK(length(revision) IN (40, 64)),
 record TEXT NOT NULL CHECK(json_valid(record))
);
CREATE UNIQUE INDEX IF NOT EXISTS request_acceptance_waivers_unique
 ON request_acceptance_waivers(request_id, criteria_version, check_id, revision);
CREATE INDEX IF NOT EXISTS request_acceptance_waivers_project
 ON request_acceptance_waivers(project_id);

CREATE TABLE IF NOT EXISTS request_acceptance_block_resolutions (
 id TEXT PRIMARY KEY,
 request_id TEXT NOT NULL REFERENCES work_requests(id),
 block_event_id TEXT NOT NULL CHECK(length(block_event_id) > 0),
 participant TEXT NOT NULL CHECK(length(participant) > 0),
 resolved_at TEXT NOT NULL CHECK(length(resolved_at) > 0),
 resolved_by TEXT NOT NULL CHECK(length(resolved_by) > 0),
 reason TEXT NOT NULL DEFAULT ''
);
CREATE UNIQUE INDEX IF NOT EXISTS request_acceptance_block_resolutions_event
 ON request_acceptance_block_resolutions(request_id, block_event_id);
CREATE INDEX IF NOT EXISTS request_acceptance_block_resolutions_request
 ON request_acceptance_block_resolutions(request_id, resolved_at);

PRAGMA user_version=39;
