-- Partial indexes supporting bounded owner overview queries without scanning
-- closed request JSON history, closed decisions, or historical idle assignments.
CREATE INDEX IF NOT EXISTS work_requests_open_row
 ON work_requests((json_extract(record,'$.state') IN ('todo','in_progress')))
 WHERE json_extract(record,'$.state') IN ('todo','in_progress');
CREATE INDEX IF NOT EXISTS work_requests_open_project
 ON work_requests(project_id)
 WHERE json_extract(record,'$.state') IN ('todo','in_progress');
CREATE INDEX IF NOT EXISTS work_requests_in_progress_row
 ON work_requests((json_extract(record,'$.state')='in_progress'))
 WHERE json_extract(record,'$.state')='in_progress';
CREATE INDEX IF NOT EXISTS work_requests_done_row
 ON work_requests((json_extract(record,'$.state') IN ('done','closed_external')))
 WHERE json_extract(record,'$.state') IN ('done','closed_external');
CREATE INDEX IF NOT EXISTS request_decisions_open
 ON request_decisions((coalesce(json_extract(record,'$.choice'),'')=''))
 WHERE coalesce(json_extract(record,'$.choice'),'')='';
CREATE INDEX IF NOT EXISTS acp_assignments_active_phase
 ON acp_assignments(phase, request_id)
 WHERE phase != 'idle';
