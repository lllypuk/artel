-- Schema v52: additive card_rework_cause_links table for explicit
-- coordinator-authored bindings from a rework transition to a specific prior
-- verified failed review finding, plus additive repeat-stop context columns
-- added in v52.go. Zero existing tables are rebuilt or dropped.

CREATE TABLE IF NOT EXISTS card_rework_cause_links (
 id TEXT PRIMARY KEY NOT NULL CHECK(length(id) = 36),
 request_id TEXT NOT NULL REFERENCES work_requests(id),
 card_id TEXT NOT NULL REFERENCES request_cards(id),
 rework_card_version INTEGER NOT NULL CHECK(rework_card_version >= 1),
 prior_review_id TEXT NOT NULL CHECK(length(prior_review_id) = 36),
 prior_finding_id TEXT NOT NULL CHECK(length(trim(prior_finding_id)) > 0),
 criterion TEXT NOT NULL CHECK(length(trim(criterion)) > 0),
 mechanism TEXT NOT NULL CHECK(length(trim(mechanism)) > 0),
 effect TEXT NOT NULL DEFAULT '',
 created_at TEXT NOT NULL CHECK(length(created_at) > 0)
);
CREATE INDEX IF NOT EXISTS card_rework_cause_links_card
 ON card_rework_cause_links(request_id, card_id, prior_review_id, rework_card_version DESC, created_at DESC);
