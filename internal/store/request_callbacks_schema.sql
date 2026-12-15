CREATE TABLE IF NOT EXISTS request_callback_bindings (
 id TEXT PRIMARY KEY,
 request_id TEXT NOT NULL REFERENCES work_requests(id),
 project_id TEXT NOT NULL REFERENCES projects(id),
 client TEXT NOT NULL CHECK(length(client) > 0 AND client = lower(trim(client))),
 conversation_id TEXT NOT NULL,
 status TEXT NOT NULL CHECK(status IN ('active','revoked')),
 version INTEGER NOT NULL CHECK(version >= 1),
 created_at TEXT NOT NULL,
 updated_at TEXT NOT NULL,
 revoked_at TEXT,
 UNIQUE(request_id, version)
);
CREATE UNIQUE INDEX IF NOT EXISTS request_callback_bindings_one_active
 ON request_callback_bindings(request_id) WHERE status='active';
CREATE INDEX IF NOT EXISTS request_callback_bindings_request_ver
 ON request_callback_bindings(request_id, version DESC);

CREATE TABLE IF NOT EXISTS request_callbacks (
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 id TEXT NOT NULL UNIQUE,
 request_id TEXT NOT NULL REFERENCES work_requests(id),
 project_id TEXT NOT NULL REFERENCES projects(id),
 binding_id TEXT NOT NULL REFERENCES request_callback_bindings(id),
 binding_version INTEGER NOT NULL CHECK(binding_version >= 1),
 client TEXT NOT NULL CHECK(length(client) > 0 AND client = lower(trim(client))),
 conversation_id TEXT NOT NULL,
 kind TEXT NOT NULL CHECK(kind IN ('decision_requested','work_blocked','request_completed')),
 source_id TEXT NOT NULL,
 state TEXT NOT NULL CHECK(state IN ('pending','dispatching','unknown','accepted','processing','replied','superseded','dismissed')),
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
 event_seq INTEGER NOT NULL DEFAULT 0 CHECK(event_seq >= 0),
 event_created_at TEXT NOT NULL DEFAULT '',
 client_ref TEXT NOT NULL DEFAULT '',
 last_failure_reason TEXT NOT NULL DEFAULT '',
 unknown_reason TEXT NOT NULL DEFAULT '',
 resolution TEXT NOT NULL DEFAULT '',
 superseded_reason TEXT NOT NULL DEFAULT '',
 replacement_callback_id TEXT NOT NULL DEFAULT '',
 created_at TEXT NOT NULL,
 updated_at TEXT NOT NULL,
 last_attempt_at TEXT,
 accepted_at TEXT,
 processing_confirmed_at TEXT,
 replied_at TEXT,
 superseded_at TEXT,
 dismissed_at TEXT,
 resolved_at TEXT
);
CREATE UNIQUE INDEX IF NOT EXISTS request_callbacks_dedupe_live
 ON request_callbacks(request_id, kind, source_id)
 WHERE state IN ('pending','dispatching','unknown','accepted','processing','replied','dismissed');
CREATE INDEX IF NOT EXISTS request_callbacks_request_seq ON request_callbacks(request_id, seq);
CREATE INDEX IF NOT EXISTS request_callbacks_project_seq ON request_callbacks(project_id, seq);
CREATE INDEX IF NOT EXISTS request_callbacks_decision ON request_callbacks(decision_id) WHERE decision_id != '';
CREATE INDEX IF NOT EXISTS request_callbacks_binding_state ON request_callbacks(binding_id, state);
CREATE UNIQUE INDEX IF NOT EXISTS request_callbacks_one_conversation_reservation
 ON request_callbacks(client, conversation_id)
 WHERE state='dispatching' OR (state='unknown' AND unknown_reason='daemon_restart');

CREATE TABLE IF NOT EXISTS request_callback_attempts (
 id TEXT PRIMARY KEY,
 callback_id TEXT NOT NULL REFERENCES request_callbacks(id),
 binding_id TEXT NOT NULL REFERENCES request_callback_bindings(id),
 conversation_id TEXT NOT NULL,
 attempt_number INTEGER NOT NULL CHECK(attempt_number >= 1),
 receiver_id TEXT NOT NULL DEFAULT '',
 state TEXT NOT NULL CHECK(state IN ('dispatching','retryable_failure','unsupported_client','unknown','accepted')),
 client_ref TEXT NOT NULL DEFAULT '',
 failure_reason TEXT NOT NULL DEFAULT '',
 unknown_reason TEXT NOT NULL DEFAULT '',
 started_at TEXT NOT NULL,
 finished_at TEXT,
 resolution TEXT NOT NULL DEFAULT '',
 resolved_at TEXT,
 UNIQUE(callback_id, attempt_number)
);
CREATE UNIQUE INDEX IF NOT EXISTS request_callback_attempts_one_dispatching
 ON request_callback_attempts(callback_id) WHERE state='dispatching';
CREATE INDEX IF NOT EXISTS request_callback_attempts_callback
 ON request_callback_attempts(callback_id, attempt_number);

PRAGMA user_version=19;
