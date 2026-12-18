-- Versioned shared request plans (Epic 14, stage A).
-- Plan versions are immutable coordinator snapshots linked to existing
-- request cards and their dependencies, without side effects on cards or ACP.
CREATE TABLE IF NOT EXISTS request_plan_versions (
 request_id TEXT NOT NULL REFERENCES work_requests(id),
 version INTEGER NOT NULL CHECK(version >= 1),
 author TEXT NOT NULL CHECK(author = 'coordinator'),
 created_at TEXT NOT NULL,
 record TEXT NOT NULL CHECK(json_valid(record)),
 PRIMARY KEY (request_id, version)
);
PRAGMA user_version=27;
