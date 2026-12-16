CREATE TABLE IF NOT EXISTS request_review_metrics (
 review_id TEXT PRIMARY KEY NOT NULL REFERENCES request_reviews(id),
 request_id TEXT NOT NULL REFERENCES work_requests(id),
 round INTEGER NOT NULL CHECK(round >= 1),
 cycle INTEGER NOT NULL CHECK(cycle >= 1),
 revmux_task TEXT NOT NULL,
 revmux_run TEXT NOT NULL,
 base_revision TEXT NOT NULL,
 head_revision TEXT NOT NULL,
 telemetry_status TEXT NOT NULL CHECK(telemetry_status IN ('complete','partial','unavailable')),
 telemetry_source TEXT NOT NULL CHECK(telemetry_source IN ('none','report','manifest','report_and_manifest')),
 revmux_started_at TEXT,
 revmux_finished_at TEXT,
 duration_ms INTEGER CHECK(duration_ms IS NULL OR duration_ms >= 0),
 tokens INTEGER CHECK(tokens IS NULL OR tokens >= 0),
 recorded_at TEXT NOT NULL,
 UNIQUE(request_id, round),
 UNIQUE(request_id, revmux_task, revmux_run),
 CHECK(
  (telemetry_status = 'unavailable' AND telemetry_source = 'none' AND duration_ms IS NULL AND tokens IS NULL)
  OR (telemetry_status = 'partial' AND telemetry_source != 'none' AND (duration_ms IS NOT NULL OR tokens IS NOT NULL))
  OR (telemetry_status = 'complete' AND telemetry_source != 'none' AND duration_ms IS NOT NULL AND tokens IS NOT NULL)
 )
);
CREATE INDEX IF NOT EXISTS request_review_metrics_request ON request_review_metrics(request_id, round);
PRAGMA user_version=21;
