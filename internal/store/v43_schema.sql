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

PRAGMA user_version=43;
