-- Schema v51: additive table card_review_repeat_stops recording durable
-- per-card stops triggered by two consecutive verified failed revmux rounds
-- with overlapping heuristic cause_keys under explicit review_policy=mvp.
-- Zero existing tables are rebuilt or dropped.

CREATE TABLE IF NOT EXISTS card_review_repeat_stops (
 stop_id TEXT PRIMARY KEY NOT NULL CHECK(length(stop_id) = 36),
 request_id TEXT NOT NULL REFERENCES work_requests(id),
 card_id TEXT NOT NULL REFERENCES request_cards(id),
 review_id TEXT NOT NULL UNIQUE CHECK(length(review_id) = 36),
 prior_review_id TEXT NOT NULL CHECK(length(prior_review_id) = 36),
 result_version INTEGER NOT NULL CHECK(result_version >= 1),
 prior_result_version INTEGER NOT NULL CHECK(prior_result_version >= 1),
 head_revision TEXT NOT NULL CHECK(length(head_revision) IN (40,64)),
 state TEXT NOT NULL CHECK(state IN ('active','cleared')),
 fingerprint_version TEXT NOT NULL CHECK(length(fingerprint_version) > 0),
 cause_keys_json TEXT NOT NULL CHECK(json_valid(cause_keys_json)),
 cause_summary TEXT NOT NULL CHECK(length(trim(cause_summary)) > 0),
 matched_findings_json TEXT NOT NULL DEFAULT '[]' CHECK(json_valid(matched_findings_json)),
 verified_controls_json TEXT NOT NULL DEFAULT '[]' CHECK(json_valid(verified_controls_json)),
 gating_count INTEGER NOT NULL DEFAULT 0 CHECK(gating_count >= 0),
 findings_truncated INTEGER NOT NULL DEFAULT 0 CHECK(findings_truncated IN (0,1)),
 next_step TEXT NOT NULL CHECK(length(trim(next_step)) > 0),
 block_event_id TEXT NOT NULL DEFAULT '',
 created_at TEXT NOT NULL CHECK(length(created_at) > 0),
 cleared_at TEXT NOT NULL DEFAULT '',
 cleared_by TEXT NOT NULL DEFAULT '' CHECK(cleared_by IN ('','owner','system')),
 clear_reason TEXT NOT NULL DEFAULT '',
 CHECK(
  (state = 'active' AND cleared_at = '' AND cleared_by = '' AND clear_reason = '')
  OR
  (state = 'cleared' AND length(cleared_at) > 0 AND cleared_by IN ('owner','system') AND length(trim(clear_reason)) > 0)
 )
);
CREATE UNIQUE INDEX IF NOT EXISTS card_review_repeat_stops_one_active
 ON card_review_repeat_stops(card_id) WHERE state = 'active';
CREATE INDEX IF NOT EXISTS card_review_repeat_stops_request_card
 ON card_review_repeat_stops(request_id, card_id, created_at);
