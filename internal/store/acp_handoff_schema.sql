-- Schema v38: claim-scoped mutation receipt links, verified turn start
-- snapshots, and server-side handoff fact message markers. Additive without
-- historical backfill.

CREATE TABLE IF NOT EXISTS acp_claim_receipts (
 receipt_key TEXT NOT NULL REFERENCES mutation_receipts(key),
 request_id TEXT NOT NULL REFERENCES work_requests(id),
 claim TEXT NOT NULL CHECK(length(claim) > 0),
 participant TEXT NOT NULL CHECK(length(participant) > 0),
 FOREIGN KEY(request_id, participant) REFERENCES acp_assignments(request_id, participant)
);
CREATE UNIQUE INDEX IF NOT EXISTS acp_claim_receipts_receipt ON acp_claim_receipts(receipt_key);
CREATE INDEX IF NOT EXISTS acp_claim_receipts_claim ON acp_claim_receipts(request_id, claim, participant);

CREATE TABLE IF NOT EXISTS acp_turn_starts (
 claim_id TEXT NOT NULL REFERENCES acp_turns(claim_id),
 request_id TEXT NOT NULL REFERENCES work_requests(id),
 participant TEXT NOT NULL CHECK(length(participant) > 0),
 branch TEXT NOT NULL CHECK(length(branch) > 0),
 start_head TEXT NOT NULL CHECK(length(start_head) IN (40, 64)),
 owner_channel_mark INTEGER CHECK(owner_channel_mark IS NULL OR owner_channel_mark > 0),
 created_at TEXT NOT NULL CHECK(length(created_at) > 0),
 FOREIGN KEY(request_id, participant) REFERENCES acp_assignments(request_id, participant)
);
CREATE UNIQUE INDEX IF NOT EXISTS acp_turn_starts_claim ON acp_turn_starts(claim_id);

CREATE TABLE IF NOT EXISTS acp_handoff_fact_messages (
 claim_id TEXT NOT NULL REFERENCES acp_turns(claim_id),
 request_id TEXT NOT NULL REFERENCES work_requests(id),
 participant TEXT NOT NULL CHECK(length(participant) > 0),
 message_id TEXT NOT NULL REFERENCES request_channel(id),
 receipt_key TEXT NOT NULL REFERENCES mutation_receipts(key),
 start_head TEXT NOT NULL CHECK(length(start_head) IN (40, 64)),
 head_revision TEXT NOT NULL CHECK(length(head_revision) IN (40, 64)),
 created_at TEXT NOT NULL CHECK(length(created_at) > 0),
 CHECK(start_head <> head_revision),
 FOREIGN KEY(request_id, participant) REFERENCES acp_assignments(request_id, participant)
);
CREATE UNIQUE INDEX IF NOT EXISTS acp_handoff_fact_messages_claim ON acp_handoff_fact_messages(claim_id);
CREATE UNIQUE INDEX IF NOT EXISTS acp_handoff_fact_messages_message ON acp_handoff_fact_messages(message_id);
CREATE UNIQUE INDEX IF NOT EXISTS acp_handoff_fact_messages_receipt ON acp_handoff_fact_messages(receipt_key);
CREATE INDEX IF NOT EXISTS acp_handoff_fact_messages_request ON acp_handoff_fact_messages(request_id);
PRAGMA user_version=38;
