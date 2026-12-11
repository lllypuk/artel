CREATE TABLE IF NOT EXISTS acp_assignments (
 request_id TEXT NOT NULL REFERENCES work_requests(id), participant TEXT NOT NULL,
 wake INTEGER NOT NULL DEFAULT 1, consumed INTEGER NOT NULL DEFAULT 0,
 claim_wake INTEGER NOT NULL DEFAULT 0, directed INTEGER NOT NULL DEFAULT 0,
 phase TEXT NOT NULL DEFAULT 'idle' CHECK(phase IN ('idle','setup','running','blocked')),
 claim TEXT NOT NULL DEFAULT '', handed_off INTEGER NOT NULL DEFAULT 0,
 session TEXT NOT NULL DEFAULT '', profile_key TEXT NOT NULL DEFAULT '',
 PRIMARY KEY(request_id,participant)
);
CREATE TABLE IF NOT EXISTS acp_cursors (
 project_id TEXT PRIMARY KEY REFERENCES projects(id), request_row INTEGER NOT NULL
);
-- Existing explicit requests acquire a coordinator to inspect their durable state.
-- Never replay an existing developer's partially executed development turn.
INSERT OR IGNORE INTO acp_assignments(request_id,participant)
 SELECT id,'coordinator' FROM work_requests WHERE json_extract(record,'$.state')!='done';
INSERT OR IGNORE INTO acp_assignments(request_id,participant,wake)
 SELECT request_id,id,json_extract(record,'$.state')='planned' FROM request_cards;
PRAGMA user_version=8;
