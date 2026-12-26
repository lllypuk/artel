CREATE TABLE IF NOT EXISTS block_reaction_bindings (
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 id TEXT NOT NULL UNIQUE,
 request_id TEXT NOT NULL REFERENCES work_requests(id),
 project_id TEXT NOT NULL REFERENCES projects(id),
 recipient_id TEXT NOT NULL CHECK(length(recipient_id) BETWEEN 1 AND 128),
 verifier TEXT NOT NULL UNIQUE CHECK(length(verifier) = 64),
 status TEXT NOT NULL CHECK(status IN ('active','revoked')),
 version INTEGER NOT NULL CHECK(version >= 1),
 created_at TEXT NOT NULL,
 updated_at TEXT NOT NULL,
 revoked_at TEXT
);
CREATE UNIQUE INDEX IF NOT EXISTS block_reaction_bindings_one_active
 ON block_reaction_bindings(request_id, recipient_id) WHERE status='active';
CREATE INDEX IF NOT EXISTS block_reaction_bindings_request_seq
 ON block_reaction_bindings(request_id, seq);

CREATE TABLE IF NOT EXISTS block_reactions (
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 id TEXT NOT NULL UNIQUE,
 request_id TEXT NOT NULL REFERENCES work_requests(id),
 project_id TEXT NOT NULL REFERENCES projects(id),
 binding_id TEXT NOT NULL REFERENCES block_reaction_bindings(id),
 recipient_id TEXT NOT NULL,
 source_id TEXT NOT NULL,
 block_source TEXT NOT NULL CHECK(block_source IN ('acp','review','acceptance_check')),
 participant TEXT NOT NULL DEFAULT '',
 review_id TEXT NOT NULL DEFAULT '',
 review_state TEXT NOT NULL DEFAULT '',
 event_id TEXT NOT NULL DEFAULT '',
 acp_claim_id TEXT NOT NULL DEFAULT '',
 state TEXT NOT NULL CHECK(state IN ('pending','received','analyzing','unknown','recommended','superseded','dismissed')),
 version INTEGER NOT NULL CHECK(version >= 1),
 attempt_count INTEGER NOT NULL DEFAULT 0 CHECK(attempt_count >= 0),
 active_attempt_id TEXT NOT NULL DEFAULT '',
 received_by TEXT NOT NULL DEFAULT '',
 last_failure_reason TEXT NOT NULL DEFAULT '',
 unknown_reason TEXT NOT NULL DEFAULT '',
 resolution TEXT NOT NULL DEFAULT '',
 superseded_reason TEXT NOT NULL DEFAULT '',
 replacement_reaction_id TEXT NOT NULL DEFAULT '',
 recommendation_json TEXT CHECK(recommendation_json IS NULL OR json_valid(recommendation_json)),
 created_at TEXT NOT NULL,
 updated_at TEXT NOT NULL,
 received_at TEXT,
 analysis_started_at TEXT,
 last_attempt_at TEXT,
 recommended_at TEXT,
 superseded_at TEXT,
 dismissed_at TEXT,
 resolved_at TEXT
);
CREATE UNIQUE INDEX IF NOT EXISTS block_reactions_dedupe_live
 ON block_reactions(request_id, recipient_id, source_id)
 WHERE state IN ('pending','received','analyzing','unknown','recommended','dismissed');
CREATE INDEX IF NOT EXISTS block_reactions_binding_seq ON block_reactions(binding_id, seq);
CREATE INDEX IF NOT EXISTS block_reactions_request_seq ON block_reactions(request_id, seq);
CREATE INDEX IF NOT EXISTS block_reactions_project_seq ON block_reactions(project_id, seq);

CREATE TABLE IF NOT EXISTS block_reaction_attempts (
 id TEXT PRIMARY KEY,
 reaction_id TEXT NOT NULL REFERENCES block_reactions(id),
 binding_id TEXT NOT NULL REFERENCES block_reaction_bindings(id),
 attempt_number INTEGER NOT NULL CHECK(attempt_number >= 1),
 handler_id TEXT NOT NULL DEFAULT '',
 state TEXT NOT NULL CHECK(state IN ('analyzing','retryable_failure','unknown','recommended','superseded')),
 failure_reason TEXT NOT NULL DEFAULT '',
 unknown_reason TEXT NOT NULL DEFAULT '',
 started_at TEXT NOT NULL,
 finished_at TEXT,
 resolution TEXT NOT NULL DEFAULT '',
 resolved_at TEXT,
 UNIQUE(reaction_id, attempt_number)
);
CREATE UNIQUE INDEX IF NOT EXISTS block_reaction_attempts_one_analyzing
 ON block_reaction_attempts(reaction_id) WHERE state='analyzing';
CREATE INDEX IF NOT EXISTS block_reaction_attempts_reaction
 ON block_reaction_attempts(reaction_id, attempt_number);

PRAGMA user_version=18;
