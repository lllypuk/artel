CREATE TABLE IF NOT EXISTS request_events (
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 event_id TEXT NOT NULL UNIQUE,
 request_id TEXT NOT NULL REFERENCES work_requests(id),
 project_id TEXT NOT NULL REFERENCES projects(id),
 kind TEXT NOT NULL CHECK(kind IN ('decision_requested','decision_answered','work_blocked','request_completed','card_done','request_closed_external')),
 occurred_at TEXT NOT NULL,
 record TEXT NOT NULL CHECK(json_valid(record))
);
CREATE INDEX IF NOT EXISTS request_events_request_seq ON request_events(request_id, seq);
CREATE INDEX IF NOT EXISTS request_events_project_seq ON request_events(project_id, seq);
PRAGMA user_version=14;
