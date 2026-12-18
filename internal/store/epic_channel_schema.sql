-- Epic-scoped cross-request decision channel (Epic 15, stage 1).
-- Messages are isolated strictly by (project_id, epic_key) and never wake
-- assignments or alter regular request_channel streams.
CREATE TABLE IF NOT EXISTS epic_channel_messages (
 project_id TEXT NOT NULL REFERENCES projects(id),
 epic_key TEXT NOT NULL,
 seq INTEGER NOT NULL CHECK(seq >= 1),
 id TEXT NOT NULL UNIQUE,
 source_request_id TEXT NOT NULL REFERENCES work_requests(id),
 author TEXT NOT NULL,
 author_role TEXT NOT NULL CHECK(author_role IN ('coordinator','developer')),
 created_at TEXT NOT NULL,
 record TEXT NOT NULL CHECK(json_valid(record)),
 PRIMARY KEY (project_id, epic_key, seq)
);
CREATE INDEX IF NOT EXISTS epic_channel_messages_source ON epic_channel_messages(source_request_id);
CREATE TABLE IF NOT EXISTS epic_channel_reads (
 request_id TEXT NOT NULL REFERENCES work_requests(id),
 participant TEXT NOT NULL,
 project_id TEXT NOT NULL REFERENCES projects(id),
 epic_key TEXT NOT NULL,
 last_read_seq INTEGER NOT NULL DEFAULT 0 CHECK(last_read_seq >= 0),
 updated_at TEXT NOT NULL,
 PRIMARY KEY (request_id, participant)
);
PRAGMA user_version=26;
