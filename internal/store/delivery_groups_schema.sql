CREATE TABLE IF NOT EXISTS project_delivery_group_policies (
 project_id TEXT PRIMARY KEY REFERENCES projects(id),
 default_mode TEXT NOT NULL CHECK(default_mode IN ('single_pr','separate_prs','auto')),
 allowed_modes_json TEXT NOT NULL,
 version INTEGER NOT NULL DEFAULT 1 CHECK(version >= 1),
 updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS delivery_groups (
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 id TEXT NOT NULL UNIQUE,
 project_id TEXT NOT NULL REFERENCES projects(id),
 selection_kind TEXT NOT NULL CHECK(selection_kind IN ('goal','request_list')),
 goal_id TEXT NOT NULL DEFAULT '',
 goal TEXT NOT NULL DEFAULT '',
 requested_mode TEXT NOT NULL CHECK(requested_mode IN ('single_pr','separate_prs','auto')),
 target_branch TEXT NOT NULL,
 source_project_root TEXT NOT NULL DEFAULT '',
 source_repo_common_dir TEXT NOT NULL DEFAULT '',
 decision_state TEXT NOT NULL CHECK(decision_state IN ('fixed','awaiting_decision','decided')),
 resolved_strategy TEXT NOT NULL DEFAULT '' CHECK(resolved_strategy IN ('','single_pr','separate_prs','partitioned')),
 decision_source TEXT NOT NULL DEFAULT '' CHECK(decision_source IN ('','agent','owner')),
 decision_agent_label TEXT NOT NULL DEFAULT '',
 decision_explanation TEXT NOT NULL DEFAULT '',
 decided_at TEXT,
 version INTEGER NOT NULL DEFAULT 1 CHECK(version >= 1),
 created_at TEXT NOT NULL,
 updated_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS delivery_groups_project_seq
 ON delivery_groups(project_id, seq);

CREATE TABLE IF NOT EXISTS delivery_group_members (
 group_id TEXT NOT NULL REFERENCES delivery_groups(id),
 request_id TEXT NOT NULL REFERENCES work_requests(id),
 position INTEGER NOT NULL CHECK(position >= 0),
 depends_on_json TEXT NOT NULL DEFAULT '[]',
 review_required INTEGER NOT NULL DEFAULT 0 CHECK(review_required IN (0,1)),
 PRIMARY KEY (group_id, request_id)
);
CREATE INDEX IF NOT EXISTS delivery_group_members_group_pos
 ON delivery_group_members(group_id, position);

CREATE TABLE IF NOT EXISTS delivery_units (
 id TEXT PRIMARY KEY,
 group_id TEXT NOT NULL REFERENCES delivery_groups(id),
 project_id TEXT NOT NULL REFERENCES projects(id),
 unit_key TEXT NOT NULL,
 merge_order INTEGER NOT NULL CHECK(merge_order >= 1),
 depends_on_units_json TEXT NOT NULL DEFAULT '[]',
 target_branch TEXT NOT NULL,
 delivery_branch TEXT NOT NULL DEFAULT '',
 base_revision TEXT NOT NULL DEFAULT '',
 assembled_revision TEXT NOT NULL DEFAULT '',
 assembly_state TEXT NOT NULL DEFAULT 'pending' CHECK(assembly_state IN ('pending','assembled','conflict')),
 assembly_kind TEXT NOT NULL DEFAULT '' CHECK(assembly_kind IN ('','direct_request','combined','rebased','conflict_resolved')),
 had_conflict INTEGER NOT NULL DEFAULT 0 CHECK(had_conflict IN (0,1)),
 conflict_summary TEXT NOT NULL DEFAULT '',
 base_changed INTEGER NOT NULL DEFAULT 0 CHECK(base_changed IN (0,1)),
 version INTEGER NOT NULL DEFAULT 1 CHECK(version >= 1),
 created_at TEXT NOT NULL,
 updated_at TEXT NOT NULL,
 UNIQUE (group_id, unit_key)
);
CREATE INDEX IF NOT EXISTS delivery_units_group_order
 ON delivery_units(group_id, merge_order, unit_key);

CREATE TABLE IF NOT EXISTS delivery_unit_members (
 unit_id TEXT NOT NULL REFERENCES delivery_units(id),
 group_id TEXT NOT NULL REFERENCES delivery_groups(id),
 request_id TEXT NOT NULL REFERENCES work_requests(id),
 position INTEGER NOT NULL CHECK(position >= 0),
 source_base_revision TEXT NOT NULL DEFAULT '',
 source_verified_revision TEXT NOT NULL DEFAULT '',
 source_branch TEXT NOT NULL DEFAULT '',
 source_review_required INTEGER NOT NULL DEFAULT 0 CHECK(source_review_required IN (0,1)),
 source_review_id TEXT NOT NULL DEFAULT '',
 PRIMARY KEY (unit_id, request_id),
 UNIQUE (group_id, request_id)
);
CREATE INDEX IF NOT EXISTS delivery_unit_members_unit_pos
 ON delivery_unit_members(unit_id, position);

CREATE TABLE IF NOT EXISTS delivery_unit_verifications (
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 id TEXT NOT NULL UNIQUE,
 unit_id TEXT NOT NULL REFERENCES delivery_units(id),
 base_revision TEXT NOT NULL,
 head_revision TEXT NOT NULL,
 checks_passed INTEGER NOT NULL CHECK(checks_passed IN (0,1)),
 checks_summary TEXT NOT NULL DEFAULT '',
 review_passed INTEGER NOT NULL CHECK(review_passed IN (0,1)),
 review_ref TEXT NOT NULL DEFAULT '',
 created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS delivery_unit_verifications_unit_seq
 ON delivery_unit_verifications(unit_id, seq);

CREATE TABLE IF NOT EXISTS delivery_unit_deliveries (
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 id TEXT NOT NULL UNIQUE,
 group_id TEXT NOT NULL REFERENCES delivery_groups(id),
 unit_id TEXT NOT NULL REFERENCES delivery_units(id),
 project_id TEXT NOT NULL REFERENCES projects(id),
 idempotency_key TEXT NOT NULL UNIQUE,
 request_path TEXT NOT NULL,
 request_hash TEXT NOT NULL,
 action TEXT NOT NULL CHECK(action IN ('publish_branch','create_pull_request','merge_target_branch','release')),
 target_branch TEXT NOT NULL,
 delivery_branch TEXT NOT NULL,
 base_revision TEXT NOT NULL,
 assembled_revision TEXT NOT NULL,
 state TEXT NOT NULL CHECK(state IN ('in_progress','succeeded','unknown','not_applied')),
 version INTEGER NOT NULL CHECK(version >= 1),
 attempt_count INTEGER NOT NULL DEFAULT 0 CHECK(attempt_count >= 0),
 active_attempt_id TEXT NOT NULL DEFAULT '',
 project_policy_version INTEGER NOT NULL DEFAULT 0 CHECK(project_policy_version >= 0),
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
CREATE UNIQUE INDEX IF NOT EXISTS delivery_unit_deliveries_active_or_final
 ON delivery_unit_deliveries(unit_id, action)
 WHERE state IN ('in_progress','unknown','succeeded');
CREATE INDEX IF NOT EXISTS delivery_unit_deliveries_unit_seq
 ON delivery_unit_deliveries(unit_id, seq);
CREATE INDEX IF NOT EXISTS delivery_unit_deliveries_group_seq
 ON delivery_unit_deliveries(group_id, seq);

CREATE TABLE IF NOT EXISTS delivery_unit_delivery_attempts (
 id TEXT PRIMARY KEY,
 delivery_id TEXT NOT NULL REFERENCES delivery_unit_deliveries(id),
 attempt_number INTEGER NOT NULL CHECK(attempt_number >= 1),
 state TEXT NOT NULL CHECK(state IN ('in_progress','succeeded','unknown','not_applied')),
 external_ref TEXT NOT NULL DEFAULT '',
 failure_reason TEXT NOT NULL DEFAULT '',
 unknown_reason TEXT NOT NULL DEFAULT '',
 started_at TEXT NOT NULL,
 finished_at TEXT,
 resolution TEXT NOT NULL DEFAULT '',
 resolved_at TEXT,
 UNIQUE (delivery_id, attempt_number)
);
CREATE UNIQUE INDEX IF NOT EXISTS delivery_unit_delivery_attempts_one_active
 ON delivery_unit_delivery_attempts(delivery_id) WHERE state='in_progress';
CREATE INDEX IF NOT EXISTS delivery_unit_delivery_attempts_delivery
 ON delivery_unit_delivery_attempts(delivery_id, attempt_number);

CREATE TABLE IF NOT EXISTS delivery_unit_ref_intents (
 unit_id TEXT PRIMARY KEY REFERENCES delivery_units(id),
 group_id TEXT NOT NULL REFERENCES delivery_groups(id),
 delivery_branch TEXT NOT NULL,
 operation TEXT NOT NULL CHECK(operation IN ('publish','delete')),
 previous_revision TEXT NOT NULL DEFAULT '',
 target_revision TEXT NOT NULL DEFAULT '',
 updated_at TEXT NOT NULL
);

PRAGMA user_version=20;
