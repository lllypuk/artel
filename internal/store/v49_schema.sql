-- Schema v49: durable owner review pause mode (local_rework / paused) pinned
-- to a specific non-passed review round and rotated pause_id for CAS, plus
-- review_candidate_ready support in request_events.
CREATE TABLE IF NOT EXISTS request_review_pauses (
 request_id TEXT PRIMARY KEY REFERENCES work_requests(id),
 pause_id TEXT NOT NULL UNIQUE CHECK(length(pause_id) = 36),
 review_id TEXT NOT NULL REFERENCES request_reviews(id),
 mode TEXT NOT NULL CHECK(mode IN ('local_rework','paused')),
 reason TEXT NOT NULL CHECK(length(trim(reason)) > 0),
 paused_by TEXT NOT NULL CHECK(paused_by = 'owner'),
 paused_at TEXT NOT NULL,
 updated_at TEXT NOT NULL
);
