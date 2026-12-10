-- Autonomous work starts only with explicit request creation. Manual project
-- tasks, queues, outcome receipts and observer state have no migration here.
CREATE TABLE IF NOT EXISTS work_requests (
 id TEXT PRIMARY KEY NOT NULL, project_id TEXT NOT NULL REFERENCES projects(id),
 record TEXT NOT NULL CHECK(json_valid(record))
);
CREATE INDEX IF NOT EXISTS work_requests_project ON work_requests(project_id);
CREATE TABLE IF NOT EXISTS request_cards (
 id TEXT PRIMARY KEY NOT NULL, request_id TEXT NOT NULL REFERENCES work_requests(id),
 record TEXT NOT NULL CHECK(json_valid(record)), UNIQUE(request_id,id)
);
CREATE TABLE IF NOT EXISTS request_transitions (
 request_id TEXT NOT NULL, card_id TEXT NOT NULL, record TEXT NOT NULL CHECK(json_valid(record)),
 FOREIGN KEY(request_id,card_id) REFERENCES request_cards(request_id,id)
);
CREATE INDEX IF NOT EXISTS request_transitions_card ON request_transitions(request_id,card_id);
CREATE TABLE IF NOT EXISTS request_channel (
 id TEXT PRIMARY KEY NOT NULL, request_id TEXT NOT NULL REFERENCES work_requests(id),
 record TEXT NOT NULL CHECK(json_valid(record))
);
CREATE INDEX IF NOT EXISTS request_channel_request ON request_channel(request_id);
CREATE TABLE IF NOT EXISTS request_decisions (
 id TEXT PRIMARY KEY NOT NULL, request_id TEXT NOT NULL REFERENCES work_requests(id),
 record TEXT NOT NULL CHECK(json_valid(record))
);
CREATE INDEX IF NOT EXISTS request_decisions_request ON request_decisions(request_id);
PRAGMA user_version=7;
