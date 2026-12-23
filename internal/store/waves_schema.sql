-- Cross-project versioned waves, immutable evaluated previews, single owner
-- approval decisions, and durable wave audit events (v34).
-- Never stores profile commands, executable paths, private HOMEs, or secrets.
CREATE TABLE IF NOT EXISTS waves (
 id TEXT PRIMARY KEY,
 title TEXT NOT NULL CHECK(title != ''),
 epic_key TEXT NOT NULL DEFAULT '',
 current_version INTEGER NOT NULL CHECK(current_version >= 1),
 latest_decision_id TEXT NOT NULL DEFAULT '',
 latest_decision_version INTEGER NOT NULL DEFAULT 0 CHECK(latest_decision_version >= 0),
 latest_decision_kind TEXT NOT NULL DEFAULT '' CHECK(latest_decision_kind IN ('','approved','rejected','cancelled')),
 created_by TEXT NOT NULL CHECK(created_by = 'owner'),
 created_at TEXT NOT NULL CHECK(created_at != ''),
 updated_at TEXT NOT NULL CHECK(updated_at != ''),
 record TEXT NOT NULL CHECK(json_valid(record))
);
CREATE INDEX IF NOT EXISTS waves_updated_at ON waves(updated_at DESC, id);

CREATE TABLE IF NOT EXISTS wave_versions (
 wave_id TEXT NOT NULL REFERENCES waves(id),
 version INTEGER NOT NULL CHECK(version >= 1),
 digest TEXT NOT NULL CHECK(length(digest) = 64),
 ready_projects INTEGER NOT NULL DEFAULT 0 CHECK(ready_projects >= 0),
 blocked_projects INTEGER NOT NULL DEFAULT 0 CHECK(blocked_projects >= 0),
 ready_items INTEGER NOT NULL DEFAULT 0 CHECK(ready_items >= 0),
 blocked_items INTEGER NOT NULL DEFAULT 0 CHECK(blocked_items >= 0),
 created_by TEXT NOT NULL CHECK(created_by = 'owner'),
 created_at TEXT NOT NULL CHECK(created_at != ''),
 record TEXT NOT NULL CHECK(json_valid(record)),
 PRIMARY KEY (wave_id, version)
);

CREATE TABLE IF NOT EXISTS wave_decisions (
 id TEXT PRIMARY KEY,
 wave_id TEXT NOT NULL,
 wave_version INTEGER NOT NULL CHECK(wave_version >= 1),
 version_digest TEXT NOT NULL CHECK(length(version_digest) = 64),
 decision TEXT NOT NULL CHECK(decision IN ('approved','rejected','cancelled')),
 actor TEXT NOT NULL CHECK(actor = 'owner'),
 comment TEXT NOT NULL DEFAULT '',
 created_at TEXT NOT NULL CHECK(created_at != ''),
 record TEXT NOT NULL CHECK(json_valid(record)),
 FOREIGN KEY (wave_id, wave_version) REFERENCES wave_versions(wave_id, version),
 UNIQUE (wave_id, wave_version)
);
CREATE INDEX IF NOT EXISTS wave_decisions_wave ON wave_decisions(wave_id, wave_version);

CREATE TABLE IF NOT EXISTS wave_events (
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 wave_id TEXT NOT NULL REFERENCES waves(id),
 wave_version INTEGER NOT NULL DEFAULT 0 CHECK(wave_version >= 0),
 decision_id TEXT NOT NULL DEFAULT '',
 action TEXT NOT NULL CHECK(action != ''),
 actor TEXT NOT NULL CHECK(actor = 'owner'),
 timestamp TEXT NOT NULL CHECK(timestamp != ''),
 detail TEXT NOT NULL CHECK(json_valid(detail))
);
CREATE INDEX IF NOT EXISTS wave_events_wave ON wave_events(wave_id, seq);

PRAGMA user_version=34;
