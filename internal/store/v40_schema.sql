-- Schema v40: follow-up request continuations anchored to verified parent
-- result.revision, plus worktree cleanup lifecycle states ('cleaning','cleaned')
-- and durable cleanup receipts. Additive without historical backfill.

CREATE TABLE IF NOT EXISTS request_continuations (
 request_id TEXT PRIMARY KEY REFERENCES work_requests(id),
 parent_request_id TEXT NOT NULL REFERENCES work_requests(id),
 root_request_id TEXT NOT NULL REFERENCES work_requests(id),
 project_id TEXT NOT NULL REFERENCES projects(id),
 chain_depth INTEGER NOT NULL CHECK(chain_depth >= 1),
 pinned_base_revision TEXT NOT NULL CHECK(length(pinned_base_revision) IN (40, 64)),
 pinned_repo_common_dir TEXT NOT NULL CHECK(length(pinned_repo_common_dir) > 0),
 carried_unmet_checks_json TEXT NOT NULL CHECK(json_valid(carried_unmet_checks_json)),
 carried_notes_json TEXT NOT NULL CHECK(json_valid(carried_notes_json)),
 parent_team_json TEXT NOT NULL CHECK(json_valid(parent_team_json)),
 created_at TEXT NOT NULL CHECK(length(created_at) > 0),
 CHECK(request_id != parent_request_id)
);
CREATE INDEX IF NOT EXISTS request_continuations_parent
 ON request_continuations(parent_request_id, created_at);
CREATE INDEX IF NOT EXISTS request_continuations_root
 ON request_continuations(root_request_id, chain_depth, created_at);
CREATE INDEX IF NOT EXISTS request_continuations_project
 ON request_continuations(project_id, created_at);

CREATE TABLE IF NOT EXISTS worktree_cleanup_receipts (
 project_id TEXT NOT NULL REFERENCES projects(id),
 key TEXT NOT NULL,
 payload_hash TEXT NOT NULL CHECK(length(payload_hash) > 0),
 status INTEGER NOT NULL,
 body BLOB NOT NULL,
 created_at TEXT NOT NULL CHECK(length(created_at) > 0),
 PRIMARY KEY(project_id, key)
);

CREATE TABLE IF NOT EXISTS worktree_cleanup_intents (
 project_id TEXT NOT NULL REFERENCES projects(id),
 key TEXT NOT NULL,
 payload_hash TEXT NOT NULL CHECK(length(payload_hash) > 0),
 target_branch TEXT NOT NULL CHECK(length(target_branch) > 0),
 target_revision TEXT NOT NULL CHECK(length(target_revision) IN (40, 64)),
 preview_digest TEXT NOT NULL CHECK(length(preview_digest) > 0),
 items_json TEXT NOT NULL CHECK(json_valid(items_json)),
 created_at TEXT NOT NULL CHECK(length(created_at) > 0),
 PRIMARY KEY(project_id, key)
);

PRAGMA user_version=40;
