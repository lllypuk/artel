-- Schema v48: explicit, bounded, owner-audited review continuation grants
-- without rewriting historical request_reviews or weakening mandatory review gates.
CREATE TABLE IF NOT EXISTS request_review_grants (
 id TEXT PRIMARY KEY,
 request_id TEXT NOT NULL REFERENCES work_requests(id),
 grant_no INTEGER NOT NULL CHECK(grant_no > 0),
 extra_rounds INTEGER NOT NULL CHECK(extra_rounds = 1),
 target_revision TEXT NOT NULL,
 expected_block_event_id TEXT NOT NULL DEFAULT '',
 expected_review_id TEXT NOT NULL DEFAULT '',
 reason TEXT NOT NULL,
 granted_by TEXT NOT NULL CHECK(granted_by = 'owner'),
 review_id TEXT NOT NULL DEFAULT '',
 granted_at TEXT NOT NULL,
 UNIQUE(request_id, grant_no)
);
CREATE INDEX IF NOT EXISTS request_review_grants_request ON request_review_grants(request_id, grant_no);
