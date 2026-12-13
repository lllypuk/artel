CREATE TABLE IF NOT EXISTS request_reviews (
 id TEXT PRIMARY KEY NOT NULL,
 request_id TEXT NOT NULL REFERENCES work_requests(id),
 round INTEGER NOT NULL CHECK(round >= 1),
 cycle INTEGER NOT NULL CHECK(cycle >= 1),
 revmux_task TEXT NOT NULL,
 revmux_run TEXT NOT NULL,
 profile TEXT NOT NULL,
 state TEXT NOT NULL CHECK(state IN ('pending','running','passed','failed','degraded','error','interrupted')),
 base_revision TEXT NOT NULL,
 head_revision TEXT NOT NULL,
 cards_json TEXT NOT NULL CHECK(json_valid(cards_json)),
 verification TEXT NOT NULL,
 retry_of TEXT NOT NULL DEFAULT '',
 claim TEXT NOT NULL DEFAULT '',
 record TEXT NOT NULL CHECK(json_valid(record)),
 UNIQUE(request_id, round),
 UNIQUE(request_id, revmux_task, revmux_run)
);
CREATE INDEX IF NOT EXISTS request_reviews_request ON request_reviews(request_id, round);
CREATE INDEX IF NOT EXISTS request_reviews_active ON request_reviews(state) WHERE state IN ('pending','running');
CREATE UNIQUE INDEX IF NOT EXISTS request_reviews_one_active ON request_reviews(request_id) WHERE state IN ('pending','running');
PRAGMA user_version=13;
