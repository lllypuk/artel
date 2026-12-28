-- Schema v43: Release 1 (v0.6.0) closed-loop foundation.
-- Slice 1A: durable per-request base_revision pinning at creation time.
CREATE TABLE IF NOT EXISTS request_pinned_bases (
 request_id TEXT PRIMARY KEY REFERENCES work_requests(id),
 base_revision TEXT NOT NULL CHECK(length(base_revision) IN (40,64)),
 repo_common_dir TEXT NOT NULL CHECK(repo_common_dir != ''),
 created_at TEXT NOT NULL CHECK(created_at != '')
);

-- Slice 1B: durable pre-spawn idempotency and single-active fencing for live
-- opt-in adapter smoke checks (prevents duplicate paid launches across races
-- or daemon restarts).
CREATE TABLE IF NOT EXISTS project_smoke_runs (
 idempotency_key TEXT PRIMARY KEY,
 project_id TEXT NOT NULL REFERENCES projects(id),
 role TEXT NOT NULL CHECK(role IN ('developer','coordinator')),
 request_hash TEXT NOT NULL CHECK(length(request_hash) = 64),
 state TEXT NOT NULL CHECK(state IN ('in_progress','completed','unknown')),
 status_code INTEGER NOT NULL DEFAULT 0,
 result_json TEXT NOT NULL DEFAULT '',
 started_at TEXT NOT NULL CHECK(length(started_at) > 0),
 finished_at TEXT
);
CREATE UNIQUE INDEX IF NOT EXISTS project_smoke_runs_one_active
 ON project_smoke_runs(project_id, role)
 WHERE state = 'in_progress';

-- Slice 1C: durable write-ahead candidate commit intents submitted by an
-- assigned developer turn and materialized via atomic Git CAS by arteld after
-- confirmed writer teardown.
CREATE TABLE IF NOT EXISTS candidate_commit_intents (
 id TEXT PRIMARY KEY,
 request_id TEXT NOT NULL REFERENCES work_requests(id),
 card_id TEXT NOT NULL,
 card_version INTEGER NOT NULL CHECK(card_version >= 1),
 claim TEXT NOT NULL UNIQUE,
 attempt_no INTEGER NOT NULL DEFAULT 1 CHECK(attempt_no >= 1),
 idempotency_key TEXT NOT NULL UNIQUE,
 summary TEXT NOT NULL CHECK(length(summary) > 0),
 expected_tip TEXT NOT NULL DEFAULT '',
 index_tree_oid TEXT NOT NULL DEFAULT '',
 tree_oid TEXT NOT NULL DEFAULT '',
 target_sha TEXT NOT NULL DEFAULT '',
 status TEXT NOT NULL CHECK(status IN ('submitted','prepared','applied','reconciled','aborted')),
 failure_reason TEXT NOT NULL DEFAULT '',
 created_at TEXT NOT NULL CHECK(length(created_at) > 0),
 updated_at TEXT NOT NULL CHECK(length(updated_at) > 0),
 FOREIGN KEY(request_id, card_id) REFERENCES request_cards(request_id, id)
);
CREATE UNIQUE INDEX IF NOT EXISTS candidate_commit_intents_one_open_per_request
 ON candidate_commit_intents(request_id)
 WHERE status IN ('submitted','prepared');

-- Slice 1D: per-request (role-level or participant/card-level) ACP profile
-- overrides for switching adapter/model as a fresh attempt inside the same
-- Request without affecting sibling requests or project-wide bindings.
CREATE TABLE IF NOT EXISTS request_profile_overrides (
 request_id TEXT NOT NULL REFERENCES work_requests(id),
 scope_kind TEXT NOT NULL CHECK(scope_kind IN ('role','participant')),
 scope_value TEXT NOT NULL CHECK(length(scope_value) > 0),
 profile_name TEXT NOT NULL CHECK(length(profile_name) > 0),
 profile_version TEXT NOT NULL CHECK(length(profile_version) = 64),
 attempt_no INTEGER NOT NULL DEFAULT 1 CHECK(attempt_no >= 1),
 updated_at TEXT NOT NULL CHECK(length(updated_at) > 0),
 PRIMARY KEY(request_id, scope_kind, scope_value)
);

PRAGMA user_version=43;
