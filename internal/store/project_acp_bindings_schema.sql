-- Durable project ACP profile bindings (references, version digests, and Git
-- repository identity only; never commands, executable paths, or secrets).
CREATE TABLE IF NOT EXISTS project_acp_bindings (
 project_id TEXT PRIMARY KEY REFERENCES projects(id),
 version INTEGER NOT NULL CHECK(version >= 1),
 canonical_root TEXT NOT NULL CHECK(canonical_root != ''),
 repo_common_dir TEXT NOT NULL CHECK(repo_common_dir != ''),
 object_format TEXT NOT NULL DEFAULT '' CHECK(object_format IN ('','sha1','sha256')),
 coordinator_profile TEXT NOT NULL CHECK(coordinator_profile != ''),
 coordinator_profile_version TEXT NOT NULL CHECK(length(coordinator_profile_version) = 64),
 developer_profile TEXT NOT NULL CHECK(developer_profile != ''),
 developer_profile_version TEXT NOT NULL CHECK(length(developer_profile_version) = 64),
 review_profile TEXT NOT NULL DEFAULT '',
 review_profile_version TEXT NOT NULL DEFAULT '' CHECK((review_profile = '' AND review_profile_version = '') OR (review_profile != '' AND length(review_profile_version) = 64)),
 research_profile TEXT NOT NULL DEFAULT '',
 research_profile_version TEXT NOT NULL DEFAULT '' CHECK((research_profile = '' AND research_profile_version = '') OR (research_profile != '' AND length(research_profile_version) = 64)),
 delivery_check_profile TEXT NOT NULL DEFAULT '',
 delivery_check_profile_version TEXT NOT NULL DEFAULT '' CHECK((delivery_check_profile = '' AND delivery_check_profile_version = '') OR (delivery_check_profile != '' AND length(delivery_check_profile_version) = 64)),
 max_concurrent_requests INTEGER NOT NULL DEFAULT 1 CHECK(max_concurrent_requests >= 1 AND max_concurrent_requests <= 8),
 created_at TEXT NOT NULL CHECK(created_at != ''),
 updated_at TEXT NOT NULL CHECK(updated_at != '')
);
CREATE INDEX IF NOT EXISTS project_acp_bindings_repo_common_dir ON project_acp_bindings(repo_common_dir);
PRAGMA user_version=33;
