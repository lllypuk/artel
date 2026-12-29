-- Schema v45: Release 3 (v0.8.0) stable monotonic short_id numbers,
-- normalized work_requests.closed_at projection, and exact
-- request_block_resolutions for Flow metrics (#583).
CREATE TABLE IF NOT EXISTS request_numbers (
 short_id INTEGER PRIMARY KEY AUTOINCREMENT,
 request_id TEXT NOT NULL UNIQUE REFERENCES work_requests(id)
);
CREATE TABLE IF NOT EXISTS request_block_resolutions (
 id TEXT PRIMARY KEY,
 request_id TEXT NOT NULL REFERENCES work_requests(id),
 block_event_id TEXT NOT NULL,
 participant TEXT NOT NULL CHECK(length(participant) > 0),
 resolved_at TEXT NOT NULL CHECK(length(resolved_at) > 0),
 resolved_by TEXT NOT NULL CHECK(length(resolved_by) > 0),
 reason TEXT NOT NULL DEFAULT '',
 UNIQUE(request_id, block_event_id)
);
CREATE INDEX IF NOT EXISTS request_block_resolutions_request_idx
 ON request_block_resolutions(request_id, resolved_at);

PRAGMA user_version=45;
