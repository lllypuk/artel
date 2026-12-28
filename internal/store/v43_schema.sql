-- Schema v43: Release 1 (v0.6.0) closed-loop foundation.
-- Slice 1A: durable per-request base_revision pinning at creation time.
CREATE TABLE IF NOT EXISTS request_pinned_bases (
 request_id TEXT PRIMARY KEY REFERENCES work_requests(id),
 base_revision TEXT NOT NULL CHECK(length(base_revision) IN (40,64)),
 repo_common_dir TEXT NOT NULL CHECK(repo_common_dir != ''),
 created_at TEXT NOT NULL CHECK(created_at != '')
);

PRAGMA user_version=43;
