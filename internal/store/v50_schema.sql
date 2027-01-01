-- Schema v50: per-task minimal deliverables (task_result_v1) with isolated
-- per-card workspaces, immutable versioned card_results, acceptance/publication
-- state, per-card reviews/grants/pauses/acceptance_runs, and per-card deliveries.
-- Historical tables (tasks, task_results, delivery_groups, merge_train_*,
-- request_reviews, request_deliveries) remain strictly untouched.

CREATE TABLE IF NOT EXISTS card_workspaces (
 card_id TEXT PRIMARY KEY NOT NULL REFERENCES request_cards(id),
 request_id TEXT NOT NULL REFERENCES work_requests(id),
 project_root TEXT NOT NULL,
 repo_common_dir TEXT NOT NULL,
 base_revision TEXT NOT NULL,
 branch TEXT NOT NULL,
 worktree_path TEXT NOT NULL,
 state TEXT NOT NULL CHECK(state IN ('binding','ready','cleaning','cleaned')),
 created_at TEXT NOT NULL,
 ready_at TEXT,
 cleaned_at TEXT,
 cleaned_target_branch TEXT,
 cleaned_target_revision TEXT,
 cleanup_key TEXT,
 worktree_dev TEXT,
 worktree_ino TEXT,
 git_file_dev TEXT,
 git_file_ino TEXT,
 admin_git_dir TEXT,
 admin_marker TEXT,
 UNIQUE(repo_common_dir, branch),
 UNIQUE(worktree_path),
 UNIQUE(admin_marker),
 CHECK(
  (state = 'binding' AND ready_at IS NULL AND cleaned_at IS NULL AND worktree_dev IS NULL AND worktree_ino IS NULL AND git_file_dev IS NULL AND git_file_ino IS NULL AND admin_git_dir IS NULL AND admin_marker IS NULL)
  OR
  (state IN ('ready','cleaning') AND ready_at IS NOT NULL AND worktree_dev IS NOT NULL AND worktree_ino IS NOT NULL AND git_file_dev IS NOT NULL AND git_file_ino IS NOT NULL AND admin_git_dir IS NOT NULL AND admin_marker IS NOT NULL)
  OR
  (state = 'cleaned' AND ready_at IS NOT NULL AND cleaned_at IS NOT NULL)
 )
);
CREATE INDEX IF NOT EXISTS card_workspaces_request ON card_workspaces(request_id, card_id);

CREATE TABLE IF NOT EXISTS card_results (
 id TEXT PRIMARY KEY NOT NULL CHECK(length(id) = 36),
 request_id TEXT NOT NULL REFERENCES work_requests(id),
 card_id TEXT NOT NULL REFERENCES request_cards(id),
 result_version INTEGER NOT NULL CHECK(result_version >= 1),
 card_version INTEGER NOT NULL CHECK(card_version >= 1),
 deliverable_kind TEXT NOT NULL CHECK(deliverable_kind IN ('git','artifact')),
 delivery_target TEXT NOT NULL CHECK(delivery_target IN ('local','mr')),
 base_revision TEXT NOT NULL DEFAULT '',
 head_revision TEXT NOT NULL DEFAULT '',
 branch TEXT NOT NULL DEFAULT '',
 artifact_id TEXT NOT NULL DEFAULT '',
 artifact_media_type TEXT NOT NULL DEFAULT '',
 artifact_digest TEXT NOT NULL DEFAULT '',
 artifact_size_bytes INTEGER NOT NULL DEFAULT 0 CHECK(artifact_size_bytes >= 0),
 artifact_content TEXT NOT NULL DEFAULT '',
 summary TEXT NOT NULL DEFAULT '',
 evidence TEXT NOT NULL DEFAULT '',
 dependencies_json TEXT NOT NULL DEFAULT '[]' CHECK(json_valid(dependencies_json)),
 author TEXT NOT NULL,
 created_at TEXT NOT NULL,
 UNIQUE(card_id, result_version),
 CHECK(
  (deliverable_kind = 'git' AND length(base_revision) IN (40,64) AND length(head_revision) IN (40,64) AND length(branch) > 0 AND artifact_id = '' AND artifact_content = '')
  OR
  (deliverable_kind = 'artifact' AND base_revision = '' AND head_revision = '' AND branch = '' AND length(artifact_id) > 0 AND length(artifact_digest) = 64)
 )
);
CREATE INDEX IF NOT EXISTS card_results_request_card ON card_results(request_id, card_id, result_version);

CREATE TRIGGER IF NOT EXISTS card_results_no_update
 BEFORE UPDATE ON card_results
BEGIN
 SELECT RAISE(ABORT, 'card_results rows are immutable');
END;

CREATE TRIGGER IF NOT EXISTS card_results_no_delete
 BEFORE DELETE ON card_results
BEGIN
 SELECT RAISE(ABORT, 'card_results rows are immutable');
END;

CREATE TABLE IF NOT EXISTS card_result_state (
 card_id TEXT PRIMARY KEY NOT NULL REFERENCES request_cards(id),
 request_id TEXT NOT NULL REFERENCES work_requests(id),
 latest_result_version INTEGER NOT NULL DEFAULT 0 CHECK(latest_result_version >= 0),
 accepted_result_version INTEGER NOT NULL DEFAULT 0 CHECK(accepted_result_version >= 0),
 accepted_at TEXT NOT NULL DEFAULT '',
 accepted_by TEXT NOT NULL DEFAULT '',
 accepted_reason TEXT NOT NULL DEFAULT '',
 acceptance_state TEXT NOT NULL DEFAULT 'none' CHECK(acceptance_state IN ('none','candidate','accepted','rework_requested','reverify_required')),
 delivery_target TEXT NOT NULL DEFAULT 'local' CHECK(delivery_target IN ('local','mr')),
 publication_state TEXT NOT NULL DEFAULT 'none' CHECK(publication_state IN ('none','pending_publish','awaiting_publish_approval','awaiting_destination','publishing','published','unknown','not_applied')),
 publication_ref TEXT NOT NULL DEFAULT '',
 updated_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS card_result_state_request ON card_result_state(request_id, card_id);

CREATE TABLE IF NOT EXISTS card_reviews (
 id TEXT PRIMARY KEY NOT NULL CHECK(length(id) = 36),
 request_id TEXT NOT NULL REFERENCES work_requests(id),
 card_id TEXT NOT NULL REFERENCES request_cards(id),
 result_version INTEGER NOT NULL CHECK(result_version >= 1),
 round INTEGER NOT NULL CHECK(round >= 1),
 cycle INTEGER NOT NULL CHECK(cycle >= 1),
 scope TEXT NOT NULL DEFAULT 'task' CHECK(scope IN ('task','chain')),
 revmux_task TEXT NOT NULL,
 revmux_run TEXT NOT NULL,
 profile TEXT NOT NULL,
 state TEXT NOT NULL CHECK(state IN ('pending','running','passed','failed','degraded','error','interrupted')),
 base_revision TEXT NOT NULL,
 head_revision TEXT NOT NULL,
 card_version INTEGER NOT NULL CHECK(card_version >= 1),
 verification TEXT NOT NULL,
 retry_of TEXT NOT NULL DEFAULT '',
 claim TEXT NOT NULL DEFAULT '',
 record TEXT NOT NULL CHECK(json_valid(record)),
 UNIQUE(card_id, round),
 UNIQUE(card_id, revmux_task, revmux_run)
);
CREATE INDEX IF NOT EXISTS card_reviews_request_card ON card_reviews(request_id, card_id, round);
CREATE INDEX IF NOT EXISTS card_reviews_active ON card_reviews(state) WHERE state IN ('pending','running');
CREATE UNIQUE INDEX IF NOT EXISTS card_reviews_one_active ON card_reviews(card_id) WHERE state IN ('pending','running');

CREATE TABLE IF NOT EXISTS card_review_grants (
 id TEXT PRIMARY KEY NOT NULL CHECK(length(id) = 36),
 request_id TEXT NOT NULL REFERENCES work_requests(id),
 card_id TEXT NOT NULL REFERENCES request_cards(id),
 grant_no INTEGER NOT NULL CHECK(grant_no > 0),
 extra_rounds INTEGER NOT NULL CHECK(extra_rounds = 1),
 target_result_version INTEGER NOT NULL CHECK(target_result_version >= 1),
 target_revision TEXT NOT NULL,
 expected_block_event_id TEXT NOT NULL DEFAULT '',
 expected_review_id TEXT NOT NULL DEFAULT '',
 reason TEXT NOT NULL,
 granted_by TEXT NOT NULL CHECK(granted_by = 'owner'),
 review_id TEXT NOT NULL DEFAULT '',
 granted_at TEXT NOT NULL,
 UNIQUE(card_id, grant_no)
);
CREATE INDEX IF NOT EXISTS card_review_grants_card ON card_review_grants(card_id, grant_no);

CREATE TABLE IF NOT EXISTS card_review_pauses (
 card_id TEXT PRIMARY KEY NOT NULL REFERENCES request_cards(id),
 request_id TEXT NOT NULL REFERENCES work_requests(id),
 pause_id TEXT NOT NULL UNIQUE CHECK(length(pause_id) = 36),
 review_id TEXT NOT NULL REFERENCES card_reviews(id),
 mode TEXT NOT NULL CHECK(mode IN ('local_rework','paused')),
 reason TEXT NOT NULL CHECK(length(trim(reason)) > 0),
 paused_by TEXT NOT NULL CHECK(paused_by = 'owner'),
 paused_at TEXT NOT NULL,
 updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS card_acceptance_runs (
 id TEXT PRIMARY KEY NOT NULL CHECK(length(id) = 36),
 request_id TEXT NOT NULL REFERENCES work_requests(id),
 card_id TEXT NOT NULL REFERENCES request_cards(id),
 result_version INTEGER NOT NULL CHECK(result_version >= 1),
 project_id TEXT NOT NULL REFERENCES projects(id),
 criteria_version INTEGER NOT NULL CHECK(criteria_version >= 1),
 check_id TEXT NOT NULL,
 verifier_profile TEXT NOT NULL,
 verifier_config_digest TEXT NOT NULL DEFAULT '',
 revision TEXT NOT NULL DEFAULT '',
 artifact_digest TEXT NOT NULL DEFAULT '',
 state TEXT NOT NULL CHECK(state IN ('queued','running','passed','failed','error','timed_out','cancelled','unavailable','interrupted')),
 attempt INTEGER NOT NULL CHECK(attempt >= 1),
 claim TEXT NOT NULL DEFAULT '',
 summary TEXT NOT NULL DEFAULT '',
 exit_code INTEGER,
 started_at TEXT NOT NULL DEFAULT '',
 finished_at TEXT NOT NULL DEFAULT '',
 superseded_by TEXT NOT NULL DEFAULT '',
 created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS card_acceptance_runs_card ON card_acceptance_runs(card_id, result_version, check_id, attempt);
CREATE UNIQUE INDEX IF NOT EXISTS card_acceptance_runs_one_active
 ON card_acceptance_runs(card_id, check_id) WHERE state IN ('queued','running') AND superseded_by = '';

-- Replace request-wide active unique indexes on candidate_commit_intents and
-- request_tech_ops with per-card unique indexes so independent task_result_v1
-- cards can submit candidates and execute tech-ops concurrently without colliding.
-- Legacy and review_flow_v1 requests keep request-wide exclusion in store tx logic.
DROP INDEX IF EXISTS candidate_commit_intents_one_open_per_request;
CREATE UNIQUE INDEX IF NOT EXISTS candidate_commit_intents_one_open_per_card
 ON candidate_commit_intents(request_id, card_id)
 WHERE status IN ('submitted','prepared');
DROP INDEX IF EXISTS request_tech_ops_one_active;
CREATE UNIQUE INDEX IF NOT EXISTS request_tech_ops_one_active_per_card
 ON request_tech_ops(request_id, card_id)
 WHERE status IN ('queued','running');

CREATE TABLE IF NOT EXISTS card_deliveries (
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 id TEXT NOT NULL UNIQUE CHECK(length(id) = 36),
 request_id TEXT NOT NULL REFERENCES work_requests(id),
 card_id TEXT NOT NULL REFERENCES request_cards(id),
 result_version INTEGER NOT NULL CHECK(result_version >= 1),
 project_id TEXT NOT NULL REFERENCES projects(id),
 idempotency_key TEXT NOT NULL UNIQUE,
 request_path TEXT NOT NULL,
 request_hash TEXT NOT NULL,
 action TEXT NOT NULL CHECK(action IN ('publish_branch','create_pull_request','merge_target_branch','release')),
 target_branch TEXT NOT NULL DEFAULT '',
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
CREATE UNIQUE INDEX IF NOT EXISTS card_deliveries_one_open
 ON card_deliveries(card_id)
 WHERE state IN ('in_progress','unknown');
CREATE UNIQUE INDEX IF NOT EXISTS card_deliveries_one_succeeded_per_version
 ON card_deliveries(card_id, result_version, action)
 WHERE state = 'succeeded';
CREATE INDEX IF NOT EXISTS card_deliveries_request_card_seq
 ON card_deliveries(request_id, card_id, seq);

CREATE TABLE IF NOT EXISTS card_delivery_attempts (
 id TEXT PRIMARY KEY NOT NULL CHECK(length(id) = 36),
 delivery_id TEXT NOT NULL REFERENCES card_deliveries(id),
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
CREATE UNIQUE INDEX IF NOT EXISTS card_delivery_attempts_one_active
 ON card_delivery_attempts(delivery_id) WHERE state='in_progress';
CREATE INDEX IF NOT EXISTS card_delivery_attempts_delivery
 ON card_delivery_attempts(delivery_id, attempt_number);
