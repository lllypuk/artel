-- Epic goal condition versions, explicit request links, and exact-version owner
-- approval decisions (Epic 16, stage 1A).
-- Only requests explicitly present in epic_goal_requests require epic goal
-- approval; ordinary v3 requests and epic_key-only requests retain v3 behavior.
CREATE TABLE IF NOT EXISTS epic_goals (
 id TEXT PRIMARY KEY,
 project_id TEXT NOT NULL REFERENCES projects(id),
 epic_key TEXT NOT NULL DEFAULT '',
 created_at TEXT NOT NULL,
 record TEXT NOT NULL CHECK(json_valid(record))
);
CREATE INDEX IF NOT EXISTS epic_goals_project ON epic_goals(project_id);

CREATE TABLE IF NOT EXISTS epic_goal_versions (
 goal_id TEXT NOT NULL REFERENCES epic_goals(id),
 version INTEGER NOT NULL CHECK(version >= 1),
 created_by TEXT NOT NULL,
 created_at TEXT NOT NULL,
 record TEXT NOT NULL CHECK(json_valid(record)),
 PRIMARY KEY (goal_id, version)
);

CREATE TABLE IF NOT EXISTS epic_goal_decisions (
 id TEXT PRIMARY KEY,
 goal_id TEXT NOT NULL,
 goal_version INTEGER NOT NULL CHECK(goal_version >= 1),
 decision TEXT NOT NULL CHECK(decision IN ('approved','deferred','rejected','changes_requested')),
 actor TEXT NOT NULL CHECK(actor = 'owner'),
 created_at TEXT NOT NULL,
 record TEXT NOT NULL CHECK(json_valid(record)),
 FOREIGN KEY (goal_id, goal_version) REFERENCES epic_goal_versions(goal_id, version),
 UNIQUE (goal_id, goal_version)
);

CREATE TABLE IF NOT EXISTS epic_goal_requests (
 request_id TEXT PRIMARY KEY REFERENCES work_requests(id),
 goal_id TEXT NOT NULL REFERENCES epic_goals(id),
 project_id TEXT NOT NULL REFERENCES projects(id),
 delivery_item_key TEXT NOT NULL DEFAULT '',
 linked_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS epic_goal_requests_goal ON epic_goal_requests(goal_id);
CREATE INDEX IF NOT EXISTS epic_goal_requests_project ON epic_goal_requests(project_id, goal_id);
CREATE UNIQUE INDEX IF NOT EXISTS epic_goal_requests_goal_item ON epic_goal_requests(goal_id, delivery_item_key) WHERE delivery_item_key != '';
PRAGMA user_version=28;
