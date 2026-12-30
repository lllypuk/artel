-- Schema v47: durable per-consumer event delivery confirmations separating
-- internal request_events recording from initiator-confirmed external delivery.
CREATE TABLE IF NOT EXISTS request_event_deliveries (
 consumer TEXT NOT NULL CHECK(length(consumer) > 0 AND length(consumer) <= 64 AND consumer = lower(trim(consumer))),
 event_id TEXT NOT NULL CHECK(length(event_id) = 36),
 event_seq INTEGER NOT NULL CHECK(event_seq >= 1),
 request_id TEXT NOT NULL REFERENCES work_requests(id),
 project_id TEXT NOT NULL REFERENCES projects(id),
 kind TEXT NOT NULL,
 delivery_ref TEXT NOT NULL DEFAULT '',
 confirmed_at TEXT NOT NULL,
 PRIMARY KEY(consumer, event_id)
);
CREATE INDEX IF NOT EXISTS request_event_deliveries_consumer_seq
 ON request_event_deliveries(consumer, event_seq);
