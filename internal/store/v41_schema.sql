-- Schema v41: optional pre-implementation Request plan approval
-- (immutable research proposal versions and request_research attempt links).
CREATE TABLE IF NOT EXISTS request_plan_proposals (
 request_id TEXT NOT NULL REFERENCES work_requests(id),
 project_id TEXT NOT NULL REFERENCES projects(id),
 version INTEGER NOT NULL CHECK(version >= 1),
 base_revision TEXT NOT NULL CHECK(base_revision != ''),
 proposal_text TEXT NOT NULL CHECK(proposal_text != ''),
 operation_id TEXT NOT NULL DEFAULT '',
 decision TEXT NOT NULL DEFAULT '' CHECK(decision IN ('','approve','revise','reject')),
 decision_note TEXT NOT NULL DEFAULT '',
 decided_at TEXT,
 created_at TEXT NOT NULL,
 PRIMARY KEY (request_id, version)
);
CREATE INDEX IF NOT EXISTS request_plan_proposals_project
 ON request_plan_proposals(project_id, request_id, version);

CREATE TABLE IF NOT EXISTS request_research_attempts (
 operation_id TEXT PRIMARY KEY REFERENCES background_operations(id),
 request_id TEXT NOT NULL REFERENCES work_requests(id),
 project_id TEXT NOT NULL REFERENCES projects(id),
 expected_version INTEGER NOT NULL CHECK(expected_version >= 0),
 revision_note TEXT NOT NULL DEFAULT '',
 repo_common_dir TEXT NOT NULL DEFAULT '',
 base_sha TEXT NOT NULL DEFAULT '',
 produced_version INTEGER CHECK(produced_version IS NULL OR produced_version >= 1),
 active INTEGER NOT NULL DEFAULT 1 CHECK(active IN (0, 1))
);
CREATE INDEX IF NOT EXISTS request_research_attempts_req
 ON request_research_attempts(request_id);
CREATE UNIQUE INDEX IF NOT EXISTS request_research_attempts_active_req
 ON request_research_attempts(request_id) WHERE active = 1;
