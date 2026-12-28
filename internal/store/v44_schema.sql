-- Schema v44: Release 2 (v0.7.0) typed candidate technical operations (Slice 2A)
-- and deterministic direct-mode orchestration + direct-only project bindings (Slice 2B).
CREATE TABLE IF NOT EXISTS request_tech_ops (
 id TEXT PRIMARY KEY,
 request_id TEXT NOT NULL REFERENCES work_requests(id),
 card_id TEXT NOT NULL,
 card_version INTEGER NOT NULL CHECK(card_version >= 1),
 revision TEXT NOT NULL CHECK(length(revision) IN (40,64)),
 kind TEXT NOT NULL CHECK(kind IN ('candidate_check','candidate_review')),
 attempt_no INTEGER NOT NULL DEFAULT 1 CHECK(attempt_no >= 1),
 profile_name TEXT NOT NULL DEFAULT '',
 profile_version TEXT NOT NULL DEFAULT '',
 claim TEXT NOT NULL DEFAULT '',
 status TEXT NOT NULL CHECK(status IN ('queued','running','passed','failed','unavailable','interrupted','superseded')),
 budget_consumed INTEGER NOT NULL DEFAULT 0 CHECK(budget_consumed IN (0,1)),
 summary TEXT NOT NULL DEFAULT '',
 findings_json TEXT NOT NULL DEFAULT '[]' CHECK(json_valid(findings_json)),
 error_code TEXT NOT NULL DEFAULT '',
 block_event_id TEXT NOT NULL DEFAULT '',
 blocked_participant TEXT NOT NULL DEFAULT '',
 created_at TEXT NOT NULL CHECK(length(created_at) > 0),
 started_at TEXT NOT NULL DEFAULT '',
 finished_at TEXT NOT NULL DEFAULT '',
 updated_at TEXT NOT NULL CHECK(length(updated_at) > 0),
 FOREIGN KEY(request_id, card_id) REFERENCES request_cards(request_id, id)
);
CREATE UNIQUE INDEX IF NOT EXISTS request_tech_ops_one_active
 ON request_tech_ops(request_id)
 WHERE status IN ('queued','running');
CREATE INDEX IF NOT EXISTS request_tech_ops_request_idx
 ON request_tech_ops(request_id, card_id, kind);
CREATE UNIQUE INDEX IF NOT EXISTS request_tech_ops_claim_unique
 ON request_tech_ops(claim)
 WHERE claim != '';

PRAGMA user_version=44;
