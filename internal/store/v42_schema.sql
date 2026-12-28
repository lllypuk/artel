-- Schema v42: sequential task MR merge train (Epic 23).
-- Strictly additive without rewriting historical records.
CREATE TABLE IF NOT EXISTS merge_train_items (
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 id TEXT NOT NULL UNIQUE,
 project_id TEXT NOT NULL REFERENCES projects(id),
 repo_queue_key TEXT NOT NULL CHECK(length(repo_queue_key) > 0),
 source_project_root TEXT NOT NULL DEFAULT '',
 source_repo_common_dir TEXT NOT NULL DEFAULT '',
 target_branch TEXT NOT NULL CHECK(length(target_branch) > 0),
 delivery_group_id TEXT REFERENCES delivery_groups(id),
 delivery_unit_id TEXT REFERENCES delivery_units(id) ON DELETE SET NULL,
 initial_request_id TEXT NOT NULL REFERENCES work_requests(id),
 current_request_id TEXT NOT NULL REFERENCES work_requests(id),
 revision_seq INTEGER NOT NULL DEFAULT 1 CHECK(revision_seq >= 1),
 approval_version INTEGER NOT NULL DEFAULT 1 CHECK(approval_version >= 1),
 depends_on_json TEXT NOT NULL DEFAULT '[]' CHECK(json_valid(depends_on_json)),
 plan_final_check_profile TEXT NOT NULL DEFAULT '',
 review_required INTEGER NOT NULL DEFAULT 0 CHECK(review_required IN (0,1)),
 state TEXT NOT NULL CHECK(state IN (
  'waiting_request','waiting_dependency','queued','assembling','verifying',
  'publishing','mr_open_ci_pending','merging','awaiting_manual_merge',
  'needs_rework','needs_decision','reconcile_required','merged','cancelled'
 )),
 wait_reason TEXT NOT NULL DEFAULT '',
 block_reason TEXT NOT NULL DEFAULT '',
 stale_reason TEXT NOT NULL DEFAULT '',
 delivery_branch TEXT NOT NULL CHECK(length(delivery_branch) > 0),
 candidate_gen INTEGER NOT NULL DEFAULT 0 CHECK(candidate_gen >= 0),
 base_revision TEXT NOT NULL DEFAULT '',
 source_request_revision TEXT NOT NULL DEFAULT '',
 assembled_revision TEXT NOT NULL DEFAULT '',
 checks_passed INTEGER NOT NULL DEFAULT 0 CHECK(checks_passed IN (0,1)),
 checks_summary TEXT NOT NULL DEFAULT '',
 review_passed INTEGER NOT NULL DEFAULT 0 CHECK(review_passed IN (0,1)),
 review_ref TEXT NOT NULL DEFAULT '',
 epic_check_required INTEGER NOT NULL DEFAULT 0 CHECK(epic_check_required IN (0,1)),
 epic_check_passed INTEGER NOT NULL DEFAULT 0 CHECK(epic_check_passed IN (0,1)),
 epic_check_summary TEXT NOT NULL DEFAULT '',
 epic_review_passed INTEGER NOT NULL DEFAULT 0 CHECK(epic_review_passed IN (0,1)),
 epic_review_ref TEXT NOT NULL DEFAULT '',
 mr_id TEXT NOT NULL DEFAULT '',
 mr_iid TEXT NOT NULL DEFAULT '',
 mr_url TEXT NOT NULL DEFAULT '',
 mr_state TEXT NOT NULL DEFAULT '' CHECK(mr_state IN ('','open','merged','closed')),
 mr_base_revision TEXT NOT NULL DEFAULT '',
 mr_head_revision TEXT NOT NULL DEFAULT '',
 ci_status TEXT NOT NULL DEFAULT '' CHECK(ci_status IN ('','pending','running','passed','failed','stale','unknown')),
 ci_base_revision TEXT NOT NULL DEFAULT '',
 ci_head_revision TEXT NOT NULL DEFAULT '',
 ci_summary TEXT NOT NULL DEFAULT '',
 merged_revision TEXT NOT NULL DEFAULT '',
 merged_at TEXT,
 local_checks_ms INTEGER NOT NULL DEFAULT 0 CHECK(local_checks_ms >= 0),
 review_ms INTEGER NOT NULL DEFAULT 0 CHECK(review_ms >= 0),
 ci_ms INTEGER NOT NULL DEFAULT 0 CHECK(ci_ms >= 0),
 queue_wait_ms INTEGER NOT NULL DEFAULT 0 CHECK(queue_wait_ms >= 0),
 queue_wait_started_at TEXT,
 ci_started_at TEXT,
 version INTEGER NOT NULL DEFAULT 1 CHECK(version >= 1),
 enqueued_at TEXT NOT NULL CHECK(length(enqueued_at) > 0),
 created_at TEXT NOT NULL CHECK(length(created_at) > 0),
 updated_at TEXT NOT NULL CHECK(length(updated_at) > 0)
);
CREATE UNIQUE INDEX IF NOT EXISTS merge_train_items_one_active_per_queue
 ON merge_train_items(repo_queue_key, target_branch)
 WHERE state IN ('assembling','verifying','publishing','merging');
CREATE UNIQUE INDEX IF NOT EXISTS merge_train_items_active_request
 ON merge_train_items(current_request_id)
 WHERE state != 'cancelled';
CREATE UNIQUE INDEX IF NOT EXISTS merge_train_items_active_delivery_unit
 ON merge_train_items(delivery_unit_id)
 WHERE delivery_unit_id IS NOT NULL AND state != 'cancelled';
CREATE INDEX IF NOT EXISTS merge_train_items_queue_order
 ON merge_train_items(repo_queue_key, target_branch, enqueued_at, seq);
CREATE INDEX IF NOT EXISTS merge_train_items_project
 ON merge_train_items(project_id, seq);
CREATE INDEX IF NOT EXISTS merge_train_items_group
 ON merge_train_items(delivery_group_id, seq)
 WHERE delivery_group_id IS NOT NULL;

CREATE TABLE IF NOT EXISTS merge_train_attempts (
 id TEXT PRIMARY KEY NOT NULL,
 item_id TEXT NOT NULL REFERENCES merge_train_items(id),
 attempt_number INTEGER NOT NULL CHECK(attempt_number >= 1),
 candidate_gen INTEGER NOT NULL CHECK(candidate_gen >= 1),
 request_id TEXT NOT NULL REFERENCES work_requests(id),
 approval_version INTEGER NOT NULL CHECK(approval_version >= 1),
 base_revision TEXT NOT NULL,
 source_request_revision TEXT NOT NULL,
 assembled_revision TEXT NOT NULL DEFAULT '',
 outcome TEXT NOT NULL CHECK(outcome IN ('running','passed','failed','conflict','stale','interrupted')),
 checks_passed INTEGER NOT NULL DEFAULT 0 CHECK(checks_passed IN (0,1)),
 checks_summary TEXT NOT NULL DEFAULT '',
 review_dispatched INTEGER NOT NULL DEFAULT 0 CHECK(review_dispatched IN (0,1)),
 review_passed INTEGER NOT NULL DEFAULT 0 CHECK(review_passed IN (0,1)),
 review_ref TEXT NOT NULL DEFAULT '',
 epic_check_ran INTEGER NOT NULL DEFAULT 0 CHECK(epic_check_ran IN (0,1)),
 epic_check_passed INTEGER NOT NULL DEFAULT 0 CHECK(epic_check_passed IN (0,1)),
 epic_check_summary TEXT NOT NULL DEFAULT '',
 epic_review_dispatched INTEGER NOT NULL DEFAULT 0 CHECK(epic_review_dispatched IN (0,1)),
 epic_review_passed INTEGER NOT NULL DEFAULT 0 CHECK(epic_review_passed IN (0,1)),
 epic_review_ref TEXT NOT NULL DEFAULT '',
 ci_status TEXT NOT NULL DEFAULT '',
 ci_summary TEXT NOT NULL DEFAULT '',
 invalidated_reason TEXT NOT NULL DEFAULT '',
 local_checks_ms INTEGER NOT NULL DEFAULT 0 CHECK(local_checks_ms >= 0),
 review_ms INTEGER NOT NULL DEFAULT 0 CHECK(review_ms >= 0),
 ci_ms INTEGER NOT NULL DEFAULT 0 CHECK(ci_ms >= 0),
 started_at TEXT NOT NULL CHECK(length(started_at) > 0),
 finished_at TEXT,
 UNIQUE(item_id, attempt_number)
);
CREATE INDEX IF NOT EXISTS merge_train_attempts_item
 ON merge_train_attempts(item_id, attempt_number);

CREATE TABLE IF NOT EXISTS merge_train_intents (
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 id TEXT NOT NULL UNIQUE,
 item_id TEXT NOT NULL REFERENCES merge_train_items(id),
 project_id TEXT NOT NULL REFERENCES projects(id),
 action TEXT NOT NULL CHECK(action IN ('publish_branch','upsert_mr','merge_mr')),
 intent_key TEXT NOT NULL UNIQUE,
 candidate_gen INTEGER NOT NULL CHECK(candidate_gen >= 1),
 state TEXT NOT NULL CHECK(state IN ('in_progress','succeeded','unknown','not_applied')),
 expected_base_revision TEXT NOT NULL,
 expected_head_revision TEXT NOT NULL,
 mr_id TEXT NOT NULL DEFAULT '',
 mr_iid TEXT NOT NULL DEFAULT '',
 mr_url TEXT NOT NULL DEFAULT '',
 external_ref TEXT NOT NULL DEFAULT '',
 merged_revision TEXT NOT NULL DEFAULT '',
 outcome_summary TEXT NOT NULL DEFAULT '',
 unknown_reason TEXT NOT NULL DEFAULT '',
 failure_reason TEXT NOT NULL DEFAULT '',
 resolution TEXT NOT NULL DEFAULT '',
 resolution_reason TEXT NOT NULL DEFAULT '',
 version INTEGER NOT NULL DEFAULT 1 CHECK(version >= 1),
 started_at TEXT NOT NULL CHECK(length(started_at) > 0),
 finished_at TEXT,
 resolved_at TEXT
);
CREATE UNIQUE INDEX IF NOT EXISTS merge_train_intents_one_open_per_action
 ON merge_train_intents(item_id, action)
 WHERE state IN ('in_progress','unknown');
CREATE INDEX IF NOT EXISTS merge_train_intents_item_seq
 ON merge_train_intents(item_id, seq);

CREATE TABLE IF NOT EXISTS merge_train_revisions (
 item_id TEXT NOT NULL REFERENCES merge_train_items(id),
 request_id TEXT NOT NULL REFERENCES work_requests(id),
 revision_seq INTEGER NOT NULL CHECK(revision_seq >= 1),
 attached_at TEXT NOT NULL CHECK(length(attached_at) > 0),
 PRIMARY KEY(item_id, revision_seq),
 UNIQUE(item_id, request_id)
);
CREATE INDEX IF NOT EXISTS merge_train_revisions_request
 ON merge_train_revisions(request_id);

CREATE TABLE IF NOT EXISTS merge_train_ref_intents (
 item_id TEXT PRIMARY KEY REFERENCES merge_train_items(id),
 delivery_branch TEXT NOT NULL,
 operation TEXT NOT NULL CHECK(operation IN ('publish','delete')),
 previous_revision TEXT NOT NULL DEFAULT '',
 target_revision TEXT NOT NULL DEFAULT '',
 updated_at TEXT NOT NULL CHECK(length(updated_at) > 0)
);

PRAGMA user_version=42;
