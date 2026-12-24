-- Historical archive of pre-v35 request channel membership (request_id, epic_key).
-- Populated once during v34->v35 upgrade for unlinked legacy requests so later
-- full JSON rewrites (start, close, close-external) never lose historical keys.
-- Never populated for new requests and never read by live execution or scheduling.
CREATE TABLE legacy_request_epic_keys (
 request_id TEXT PRIMARY KEY REFERENCES work_requests(id),
 project_id TEXT NOT NULL REFERENCES projects(id),
 epic_key TEXT NOT NULL CHECK(epic_key != '')
);
CREATE INDEX legacy_request_epic_keys_project_key ON legacy_request_epic_keys(project_id, epic_key);
