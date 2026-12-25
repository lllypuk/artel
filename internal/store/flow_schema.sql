-- Schema v37: flow units, attempt chains, external check tracking, and
-- per-project calendar timezone settings. Additive without historical backfill.
CREATE TABLE IF NOT EXISTS flow_project_calendars (
 project_id TEXT PRIMARY KEY NOT NULL REFERENCES projects(id),
 timezone TEXT NOT NULL CHECK(length(timezone) > 0),
 created_at TEXT NOT NULL CHECK(length(created_at) > 0)
);

CREATE TABLE IF NOT EXISTS flow_units (
 id TEXT PRIMARY KEY NOT NULL,
 project_id TEXT NOT NULL REFERENCES projects(id),
 boundary TEXT NOT NULL CHECK(boundary IN ('local_acceptance','target_branch')),
 target_branch TEXT NOT NULL DEFAULT '',
 arrived_at TEXT NOT NULL CHECK(length(arrived_at) > 0),
 committed_at TEXT,
 current_attempt_seq INTEGER NOT NULL CHECK(current_attempt_seq >= 1),
 current_request_id TEXT NOT NULL REFERENCES work_requests(id),
 outcome TEXT NOT NULL DEFAULT '' CHECK(outcome IN ('','delivered','cancelled')),
 delivery_source TEXT NOT NULL DEFAULT '' CHECK(delivery_source IN ('','local_close','owner_confirm_done','owner_confirm_external')),
 delivered_at TEXT,
 delivered_recorded_at TEXT,
 delivered_request_id TEXT REFERENCES work_requests(id),
 delivered_revision TEXT NOT NULL DEFAULT '',
 delivered_target_branch TEXT NOT NULL DEFAULT '',
 delivered_target_revision TEXT NOT NULL DEFAULT '',
 cancelled_at TEXT,
 cancelled_request_id TEXT REFERENCES work_requests(id),
 cancelled_reason TEXT NOT NULL DEFAULT '',
 created_at TEXT NOT NULL CHECK(length(created_at) > 0),
 updated_at TEXT NOT NULL CHECK(length(updated_at) > 0),
 CHECK(
  (boundary = 'local_acceptance' AND target_branch = '')
  OR (boundary = 'target_branch' AND length(target_branch) > 0)
 ),
 CHECK(
  (outcome = '' AND delivery_source = '' AND delivered_at IS NULL AND delivered_recorded_at IS NULL AND delivered_request_id IS NULL AND delivered_revision = '' AND delivered_target_branch = '' AND delivered_target_revision = '' AND cancelled_at IS NULL AND cancelled_request_id IS NULL AND cancelled_reason = '')
  OR (outcome = 'delivered' AND delivery_source != '' AND delivered_at IS NOT NULL AND delivered_recorded_at IS NOT NULL AND delivered_request_id IS NOT NULL AND length(delivered_revision) IN (40, 64) AND cancelled_at IS NULL AND cancelled_request_id IS NULL AND cancelled_reason = '' AND ((boundary = 'local_acceptance' AND delivered_target_branch = '' AND delivered_target_revision = '') OR (boundary = 'target_branch' AND delivered_target_branch = target_branch AND length(delivered_target_revision) IN (40, 64))))
  OR (outcome = 'cancelled' AND delivery_source = '' AND delivered_at IS NULL AND delivered_recorded_at IS NULL AND delivered_request_id IS NULL AND delivered_revision = '' AND delivered_target_branch = '' AND delivered_target_revision = '' AND cancelled_at IS NOT NULL AND cancelled_request_id IS NOT NULL AND length(cancelled_reason) > 0)
 )
);
CREATE INDEX IF NOT EXISTS flow_units_project_arrived ON flow_units(project_id, arrived_at, id);
CREATE INDEX IF NOT EXISTS flow_units_project_committed ON flow_units(project_id, committed_at, id);
CREATE INDEX IF NOT EXISTS flow_units_project_delivered ON flow_units(project_id, delivered_at, id);
CREATE INDEX IF NOT EXISTS flow_units_project_outcome ON flow_units(project_id, outcome, id);
CREATE UNIQUE INDEX IF NOT EXISTS flow_units_current_request ON flow_units(current_request_id);

CREATE TABLE IF NOT EXISTS flow_attempts (
 unit_id TEXT NOT NULL REFERENCES flow_units(id),
 attempt_seq INTEGER NOT NULL CHECK(attempt_seq >= 1),
 request_id TEXT NOT NULL UNIQUE REFERENCES work_requests(id),
 previous_request_id TEXT REFERENCES work_requests(id),
 linked_at TEXT NOT NULL CHECK(length(linked_at) > 0),
 PRIMARY KEY (unit_id, attempt_seq),
 CHECK((attempt_seq = 1 AND previous_request_id IS NULL) OR (attempt_seq > 1 AND previous_request_id IS NOT NULL))
);
CREATE INDEX IF NOT EXISTS flow_attempts_unit_seq ON flow_attempts(unit_id, attempt_seq);
CREATE UNIQUE INDEX IF NOT EXISTS flow_attempts_prev_request ON flow_attempts(previous_request_id) WHERE previous_request_id IS NOT NULL;

CREATE TABLE IF NOT EXISTS flow_checks (
 id TEXT PRIMARY KEY NOT NULL,
 project_id TEXT NOT NULL REFERENCES projects(id),
 unit_id TEXT NOT NULL REFERENCES flow_units(id),
 request_id TEXT NOT NULL REFERENCES work_requests(id),
 kind TEXT NOT NULL CHECK(kind IN ('pre_mr','ci','other')),
 attempt INTEGER NOT NULL CHECK(attempt >= 1),
 base_revision TEXT NOT NULL CHECK(length(base_revision) IN (40, 64)),
 head_revision TEXT NOT NULL CHECK(length(head_revision) IN (40, 64)),
 started_at TEXT NOT NULL CHECK(length(started_at) > 0),
 finished_at TEXT,
 outcome TEXT NOT NULL DEFAULT '' CHECK(outcome IN ('','passed','failed','cancelled','unknown')),
 UNIQUE(request_id, kind, attempt),
 CHECK((finished_at IS NULL AND outcome = '') OR (finished_at IS NOT NULL AND outcome != ''))
);
CREATE INDEX IF NOT EXISTS flow_checks_project_req ON flow_checks(project_id, request_id, started_at, id);
CREATE INDEX IF NOT EXISTS flow_checks_unit_started ON flow_checks(unit_id, started_at, id);
PRAGMA user_version=37;
