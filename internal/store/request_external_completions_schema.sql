CREATE TABLE IF NOT EXISTS request_external_completions (
  request_id TEXT PRIMARY KEY REFERENCES work_requests(id),
  claimed_revision TEXT NOT NULL CHECK(length(claimed_revision) IN (40, 64)),
  claimed_assistance_source TEXT NOT NULL CHECK(claimed_assistance_source IN ('human','initiator_agent','unknown')),
  recorded_at TEXT NOT NULL CHECK(length(recorded_at) > 0),
  recorded_by_credential TEXT NOT NULL CHECK(recorded_by_credential IN ('owner'))
);

PRAGMA user_version=23;
