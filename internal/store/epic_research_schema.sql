-- Shared background operation lifecycle/slot accounting and epic research
-- attempt bindings (Epic 16, stage 2C).
-- Future operation kinds reuse background_operations for slot limits,
-- workspace tracking, and crash recovery without rewriting queue accounting.
CREATE TABLE IF NOT EXISTS background_operations (
 id TEXT PRIMARY KEY,
 kind TEXT NOT NULL CHECK(kind != ''),
 project_id TEXT NOT NULL REFERENCES projects(id),
 workspace TEXT NOT NULL CHECK(workspace != ''),
 state TEXT NOT NULL CHECK(state IN ('queued','setup','running','succeeded','failed','superseded','unknown')),
 claim TEXT NOT NULL DEFAULT '',
 reason_code TEXT NOT NULL DEFAULT '',
 queue_turn INTEGER NOT NULL DEFAULT 0,
 created_at TEXT NOT NULL,
 updated_at TEXT NOT NULL,
 started_at TEXT,
 finished_at TEXT
);
CREATE INDEX IF NOT EXISTS background_operations_project_state ON background_operations(project_id, state);
CREATE INDEX IF NOT EXISTS background_operations_project_turn ON background_operations(project_id, queue_turn);
CREATE INDEX IF NOT EXISTS background_operations_workspace_state ON background_operations(workspace, state);
CREATE INDEX IF NOT EXISTS background_operations_kind_state ON background_operations(kind, state);

CREATE TABLE IF NOT EXISTS epic_research_attempts (
 operation_id TEXT PRIMARY KEY REFERENCES background_operations(id),
 goal_id TEXT NOT NULL REFERENCES epic_goals(id),
 project_id TEXT NOT NULL REFERENCES projects(id),
 expected_version INTEGER NOT NULL CHECK(expected_version >= 0),
 decision_id TEXT NOT NULL DEFAULT '',
 repo_common_dir TEXT NOT NULL CHECK(repo_common_dir != ''),
 base_sha TEXT NOT NULL CHECK(base_sha != ''),
 produced_version INTEGER CHECK(produced_version IS NULL OR produced_version >= 1),
 active INTEGER NOT NULL DEFAULT 1 CHECK(active IN (0, 1))
);
CREATE INDEX IF NOT EXISTS epic_research_attempts_goal ON epic_research_attempts(goal_id);
CREATE UNIQUE INDEX IF NOT EXISTS epic_research_attempts_active_goal ON epic_research_attempts(goal_id) WHERE active = 1;
PRAGMA user_version=30;
