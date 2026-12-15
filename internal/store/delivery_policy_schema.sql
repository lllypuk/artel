CREATE TABLE IF NOT EXISTS project_delivery_policies (
 project_id TEXT PRIMARY KEY REFERENCES projects(id),
 publish_branch INTEGER NOT NULL DEFAULT 0 CHECK(publish_branch IN (0,1)),
 create_pull_request INTEGER NOT NULL DEFAULT 0 CHECK(create_pull_request IN (0,1)),
 merge_target_branch INTEGER NOT NULL DEFAULT 0 CHECK(merge_target_branch IN (0,1)),
 allow_release INTEGER NOT NULL DEFAULT 0 CHECK(allow_release IN (0,1)),
 version INTEGER NOT NULL DEFAULT 1 CHECK(version >= 1),
 updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS request_delivery_policies (
 request_id TEXT PRIMARY KEY REFERENCES work_requests(id),
 project_id TEXT NOT NULL REFERENCES projects(id),
 publish_branch INTEGER CHECK(publish_branch IS NULL OR publish_branch IN (0,1)),
 create_pull_request INTEGER CHECK(create_pull_request IS NULL OR create_pull_request IN (0,1)),
 merge_target_branch INTEGER CHECK(merge_target_branch IS NULL OR merge_target_branch IN (0,1)),
 allow_release INTEGER CHECK(allow_release IS NULL OR allow_release IN (0,1)),
 version INTEGER NOT NULL DEFAULT 1 CHECK(version >= 1),
 updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS request_deliveries (
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 id TEXT NOT NULL UNIQUE,
 request_id TEXT NOT NULL REFERENCES work_requests(id),
 project_id TEXT NOT NULL REFERENCES projects(id),
 idempotency_key TEXT NOT NULL UNIQUE,
 request_path TEXT NOT NULL,
 request_hash TEXT NOT NULL,
 action TEXT NOT NULL CHECK(action IN ('publish_branch','create_pull_request','merge_target_branch','release')),
 verified_revision TEXT NOT NULL,
 base_revision TEXT NOT NULL,
 branch TEXT NOT NULL,
 state TEXT NOT NULL CHECK(state IN ('in_progress','succeeded','unknown','not_applied')),
 version INTEGER NOT NULL CHECK(version >= 1),
 attempt_count INTEGER NOT NULL DEFAULT 0 CHECK(attempt_count >= 0),
 active_attempt_id TEXT NOT NULL DEFAULT '',
 project_policy_version INTEGER NOT NULL DEFAULT 0 CHECK(project_policy_version >= 0),
 request_limit_version INTEGER NOT NULL DEFAULT 0 CHECK(request_limit_version >= 0),
 external_ref TEXT NOT NULL DEFAULT '',
 outcome_summary TEXT NOT NULL DEFAULT '',
 unknown_reason TEXT NOT NULL DEFAULT '',
 failure_reason TEXT NOT NULL DEFAULT '',
 resolution TEXT NOT NULL DEFAULT '',
 resolution_reason TEXT NOT NULL DEFAULT '',
 created_at TEXT NOT NULL,
 updated_at TEXT NOT NULL,
 finished_at TEXT,
 resolved_at TEXT
);
CREATE UNIQUE INDEX IF NOT EXISTS request_deliveries_active_or_final
 ON request_deliveries(request_id, action)
 WHERE state IN ('in_progress','unknown','succeeded');
CREATE INDEX IF NOT EXISTS request_deliveries_request_seq
 ON request_deliveries(request_id, seq);
CREATE INDEX IF NOT EXISTS request_deliveries_project_seq
 ON request_deliveries(project_id, seq);

CREATE TABLE IF NOT EXISTS request_delivery_attempts (
 id TEXT PRIMARY KEY,
 delivery_id TEXT NOT NULL REFERENCES request_deliveries(id),
 attempt_number INTEGER NOT NULL CHECK(attempt_number >= 1),
 state TEXT NOT NULL CHECK(state IN ('in_progress','succeeded','unknown','not_applied')),
 external_ref TEXT NOT NULL DEFAULT '',
 failure_reason TEXT NOT NULL DEFAULT '',
 unknown_reason TEXT NOT NULL DEFAULT '',
 started_at TEXT NOT NULL,
 finished_at TEXT,
 resolution TEXT NOT NULL DEFAULT '',
 resolved_at TEXT,
 UNIQUE(delivery_id, attempt_number)
);
CREATE UNIQUE INDEX IF NOT EXISTS request_delivery_attempts_one_active
 ON request_delivery_attempts(delivery_id) WHERE state='in_progress';
CREATE INDEX IF NOT EXISTS request_delivery_attempts_delivery
 ON request_delivery_attempts(delivery_id, attempt_number);

PRAGMA user_version=19;
