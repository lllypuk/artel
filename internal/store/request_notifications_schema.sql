CREATE TABLE IF NOT EXISTS request_notification_bindings (
 id TEXT PRIMARY KEY,
 request_id TEXT NOT NULL REFERENCES work_requests(id),
 project_id TEXT NOT NULL REFERENCES projects(id),
 client TEXT NOT NULL CHECK(length(client) > 0 AND client = lower(trim(client))),
 session_id TEXT NOT NULL,
 delivery_mode TEXT NOT NULL CHECK(delivery_mode IN ('notify_only')),
 status TEXT NOT NULL CHECK(status IN ('active','revoked')),
 version INTEGER NOT NULL CHECK(version >= 1),
 created_at TEXT NOT NULL,
 updated_at TEXT NOT NULL,
 revoked_at TEXT,
 UNIQUE(request_id, version)
);
CREATE UNIQUE INDEX IF NOT EXISTS request_notification_bindings_one_active
 ON request_notification_bindings(request_id) WHERE status='active';
CREATE INDEX IF NOT EXISTS request_notification_bindings_request_ver
 ON request_notification_bindings(request_id, version DESC);

CREATE TABLE IF NOT EXISTS request_notifications (
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 id TEXT NOT NULL UNIQUE,
 request_id TEXT NOT NULL REFERENCES work_requests(id),
 project_id TEXT NOT NULL REFERENCES projects(id),
 binding_id TEXT NOT NULL REFERENCES request_notification_bindings(id),
 binding_version INTEGER NOT NULL CHECK(binding_version >= 1),
 client TEXT NOT NULL CHECK(length(client) > 0 AND client = lower(trim(client))),
 session_id TEXT NOT NULL,
 delivery_mode TEXT NOT NULL CHECK(delivery_mode IN ('notify_only')),
 kind TEXT NOT NULL CHECK(kind IN ('decision_requested','work_blocked','request_completed')),
 source_id TEXT NOT NULL,
 state TEXT NOT NULL CHECK(state IN ('pending','delivering','unknown','queued','confirmed','superseded','dismissed')),
 version INTEGER NOT NULL CHECK(version >= 1),
 attempt_count INTEGER NOT NULL DEFAULT 0 CHECK(attempt_count >= 0),
 active_attempt_id TEXT NOT NULL DEFAULT '',
 decision_id TEXT NOT NULL DEFAULT '',
 block_source TEXT NOT NULL DEFAULT '',
 participant TEXT NOT NULL DEFAULT '',
 review_id TEXT NOT NULL DEFAULT '',
 review_state TEXT NOT NULL DEFAULT '',
 revision TEXT NOT NULL DEFAULT '',
 event_id TEXT NOT NULL DEFAULT '',
 last_failure_reason TEXT NOT NULL DEFAULT '',
 unknown_reason TEXT NOT NULL DEFAULT '',
 confirmed_by TEXT NOT NULL DEFAULT '',
 resolution TEXT NOT NULL DEFAULT '',
 superseded_reason TEXT NOT NULL DEFAULT '',
 replacement_notification_id TEXT NOT NULL DEFAULT '',
 created_at TEXT NOT NULL,
 updated_at TEXT NOT NULL,
 last_attempt_at TEXT,
 queued_at TEXT,
 confirmed_at TEXT,
 superseded_at TEXT,
 dismissed_at TEXT,
 resolved_at TEXT
);
CREATE UNIQUE INDEX IF NOT EXISTS request_notifications_dedupe_live
 ON request_notifications(request_id, kind, source_id)
 WHERE state IN ('pending','delivering','unknown','queued','confirmed','dismissed');
CREATE INDEX IF NOT EXISTS request_notifications_request_seq ON request_notifications(request_id, seq);
CREATE INDEX IF NOT EXISTS request_notifications_project_seq ON request_notifications(project_id, seq);
CREATE INDEX IF NOT EXISTS request_notifications_decision ON request_notifications(decision_id) WHERE decision_id != '';
CREATE INDEX IF NOT EXISTS request_notifications_binding_state ON request_notifications(binding_id, state);
CREATE UNIQUE INDEX IF NOT EXISTS request_notifications_one_session_reservation
 ON request_notifications(client, session_id)
 WHERE state='delivering' OR (state='unknown' AND unknown_reason='daemon_restart');

CREATE TABLE IF NOT EXISTS request_notification_attempts (
 id TEXT PRIMARY KEY,
 notification_id TEXT NOT NULL REFERENCES request_notifications(id),
 binding_id TEXT NOT NULL REFERENCES request_notification_bindings(id),
 session_id TEXT NOT NULL,
 attempt_number INTEGER NOT NULL CHECK(attempt_number >= 1),
 receiver_id TEXT NOT NULL DEFAULT '',
 state TEXT NOT NULL CHECK(state IN ('delivering','retryable_failure','unknown','queued','confirmed')),
 failure_reason TEXT NOT NULL DEFAULT '',
 unknown_reason TEXT NOT NULL DEFAULT '',
 started_at TEXT NOT NULL,
 finished_at TEXT,
 resolution TEXT NOT NULL DEFAULT '',
 resolved_at TEXT,
 UNIQUE(notification_id, attempt_number)
);
CREATE UNIQUE INDEX IF NOT EXISTS request_notification_attempts_one_delivering
 ON request_notification_attempts(notification_id) WHERE state='delivering';
CREATE INDEX IF NOT EXISTS request_notification_attempts_notification
 ON request_notification_attempts(notification_id, attempt_number);

PRAGMA user_version=16;
