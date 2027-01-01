package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

const requestEventsV50Schema = `CREATE TABLE IF NOT EXISTS request_events (
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 event_id TEXT NOT NULL UNIQUE,
 request_id TEXT NOT NULL REFERENCES work_requests(id),
 project_id TEXT NOT NULL REFERENCES projects(id),
 kind TEXT NOT NULL CHECK(kind IN (
  'decision_requested','decision_answered','work_blocked','request_completed','card_done','request_closed_external',
  'plan_proposal_ready','plan_approved','plan_revision_requested','plan_rejected','plan_research_blocked',
  'review_candidate_ready','card_result_accepted','card_delivery_updated'
 )),
 occurred_at TEXT NOT NULL,
 record TEXT NOT NULL CHECK(json_valid(record))
);
CREATE INDEX IF NOT EXISTS request_events_request_seq ON request_events(request_id, seq);
CREATE INDEX IF NOT EXISTS request_events_project_seq ON request_events(project_id, seq);`

const flowUnitsV50Schema = `CREATE TABLE IF NOT EXISTS flow_units (
 id TEXT PRIMARY KEY NOT NULL,
 project_id TEXT NOT NULL REFERENCES projects(id),
 boundary TEXT NOT NULL CHECK(boundary IN ('local_acceptance','target_branch')),
 target_branch TEXT NOT NULL DEFAULT '',
 arrived_at TEXT NOT NULL CHECK(length(arrived_at) > 0),
 committed_at TEXT,
 current_attempt_seq INTEGER NOT NULL CHECK(current_attempt_seq >= 1),
 current_request_id TEXT NOT NULL REFERENCES work_requests(id),
 outcome TEXT NOT NULL DEFAULT '' CHECK(outcome IN ('','delivered','cancelled')),
 delivery_source TEXT NOT NULL DEFAULT '' CHECK(delivery_source IN ('','local_close','owner_confirm_done','owner_confirm_external')),
 delivered_at TEXT,
 delivered_recorded_at TEXT,
 delivered_request_id TEXT REFERENCES work_requests(id),
 delivered_revision TEXT NOT NULL DEFAULT '',
 delivered_target_branch TEXT NOT NULL DEFAULT '',
 delivered_target_revision TEXT NOT NULL DEFAULT '',
 cancelled_at TEXT,
 cancelled_request_id TEXT REFERENCES work_requests(id),
 cancelled_reason TEXT NOT NULL DEFAULT '',
 created_at TEXT NOT NULL CHECK(length(created_at) > 0),
 updated_at TEXT NOT NULL CHECK(length(updated_at) > 0),
 CHECK(
  (boundary = 'local_acceptance' AND target_branch = '')
  OR (boundary = 'target_branch' AND length(target_branch) > 0)
 ),
 CHECK(
  (outcome = '' AND delivery_source = '' AND delivered_at IS NULL AND delivered_recorded_at IS NULL AND delivered_request_id IS NULL AND delivered_revision = '' AND delivered_target_branch = '' AND delivered_target_revision = '' AND cancelled_at IS NULL AND cancelled_request_id IS NULL AND cancelled_reason = '')
  OR (outcome = 'delivered' AND delivery_source != '' AND delivered_at IS NOT NULL AND delivered_recorded_at IS NOT NULL AND delivered_request_id IS NOT NULL AND cancelled_at IS NULL AND cancelled_request_id IS NULL AND cancelled_reason = '' AND ((boundary = 'local_acceptance' AND (delivered_revision = '' OR length(delivered_revision) IN (40, 64)) AND delivered_target_branch = '' AND delivered_target_revision = '') OR (boundary = 'target_branch' AND length(delivered_revision) IN (40, 64) AND delivered_target_branch = target_branch AND length(delivered_target_revision) IN (40, 64))))
  OR (outcome = 'cancelled' AND delivery_source = '' AND delivered_at IS NULL AND delivered_recorded_at IS NULL AND delivered_request_id IS NULL AND delivered_revision = '' AND delivered_target_branch = '' AND delivered_target_revision = '' AND cancelled_at IS NOT NULL AND cancelled_request_id IS NOT NULL AND length(cancelled_reason) > 0)
 )
);
CREATE INDEX IF NOT EXISTS flow_units_project_arrived ON flow_units(project_id, arrived_at, id);
CREATE INDEX IF NOT EXISTS flow_units_project_committed ON flow_units(project_id, committed_at, id);
CREATE INDEX IF NOT EXISTS flow_units_project_delivered ON flow_units(project_id, delivered_at, id);
CREATE INDEX IF NOT EXISTS flow_units_project_outcome ON flow_units(project_id, outcome, id);
CREATE UNIQUE INDEX IF NOT EXISTS flow_units_current_request ON flow_units(current_request_id);`

var v50SchemaQueries = []string{
	"SELECT workspace_mode FROM projects LIMIT 0",
	"SELECT card_id,request_id,project_root,repo_common_dir,base_revision,branch,worktree_path,state,created_at,ready_at,cleaned_at,cleaned_target_branch,cleaned_target_revision,cleanup_key,worktree_dev,worktree_ino,git_file_dev,git_file_ino,admin_git_dir,admin_marker FROM card_workspaces LIMIT 0",
	"SELECT id,request_id,card_id,result_version,card_version,deliverable_kind,delivery_target,base_revision,head_revision,branch,artifact_id,artifact_media_type,artifact_digest,artifact_size_bytes,artifact_content,summary,evidence,dependencies_json,author,created_at FROM card_results LIMIT 0",
	"SELECT card_id,request_id,latest_result_version,accepted_result_version,accepted_at,accepted_by,accepted_reason,acceptance_state,delivery_target,publication_state,publication_ref,updated_at FROM card_result_state LIMIT 0",
	"SELECT id,request_id,card_id,result_version,round,cycle,scope,revmux_task,revmux_run,profile,state,base_revision,head_revision,card_version,verification,retry_of,claim,record FROM card_reviews LIMIT 0",
	"SELECT id,request_id,card_id,grant_no,extra_rounds,target_result_version,target_revision,expected_block_event_id,expected_review_id,reason,granted_by,review_id,granted_at FROM card_review_grants LIMIT 0",
	"SELECT card_id,request_id,pause_id,review_id,mode,reason,paused_by,paused_at,updated_at FROM card_review_pauses LIMIT 0",
	"SELECT id,request_id,card_id,result_version,project_id,criteria_version,check_id,verifier_profile,verifier_config_digest,revision,artifact_digest,state,attempt,claim,summary,exit_code,started_at,finished_at,superseded_by,created_at FROM card_acceptance_runs LIMIT 0",
	"SELECT seq,id,request_id,card_id,result_version,project_id,idempotency_key,request_path,request_hash,action,target_branch,verified_revision,base_revision,branch,state,version,attempt_count,active_attempt_id,project_policy_version,request_limit_version,external_ref,outcome_summary,unknown_reason,failure_reason,resolution,resolution_reason,created_at,updated_at,finished_at,resolved_at FROM card_deliveries LIMIT 0",
	"SELECT id,delivery_id,attempt_number,state,external_ref,failure_reason,unknown_reason,started_at,finished_at,resolution,resolved_at FROM card_delivery_attempts LIMIT 0",
}

func migrateV50(ctx context.Context, tx *sql.Tx, version int) error {
	if version < 50 {
		hasMode, err := hasColumn(ctx, tx, "projects", "workspace_mode")
		if err != nil {
			return err
		}
		if !hasMode {
			if _, err := tx.ExecContext(ctx, `ALTER TABLE projects ADD COLUMN workspace_mode TEXT NOT NULL DEFAULT 'git' CHECK(workspace_mode IN ('git','none'))`); err != nil {
				return fmt.Errorf("add v50 projects.workspace_mode: %w", err)
			}
		}
		if _, err := tx.ExecContext(ctx, v50Schema); err != nil {
			return fmt.Errorf("create v50 task_result schema: %w", err)
		}
		if err := upgradeRequestEventsV50(ctx, tx); err != nil {
			return err
		}
		if err := upgradeFlowUnitsV50(ctx, tx); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "PRAGMA user_version=50;"); err != nil {
			return fmt.Errorf("set schema version 50: %w", err)
		}
	}
	return requireV50SchemaTx(ctx, tx)
}

func upgradeRequestEventsV50(ctx context.Context, tx *sql.Tx) error {
	var evDDL string
	if err := tx.QueryRowContext(ctx, "SELECT coalesce(sql,'') FROM sqlite_master WHERE type='table' AND name='request_events'").Scan(&evDDL); err != nil {
		return fmt.Errorf("read v50 request_events ddl: %w", err)
	}
	if strings.Contains(evDDL, "'card_result_accepted'") && strings.Contains(evDDL, "'card_delivery_updated'") {
		return nil
	}
	var prevSeq int64
	if err := tx.QueryRowContext(ctx, "SELECT coalesce((SELECT seq FROM sqlite_sequence WHERE name='request_events'), 0)").Scan(&prevSeq); err != nil {
		return fmt.Errorf("read v50 request_events sqlite_sequence: %w", err)
	}
	var maxRowSeq int64
	if err := tx.QueryRowContext(ctx, "SELECT coalesce(max(seq), 0) FROM request_events").Scan(&maxRowSeq); err != nil {
		return fmt.Errorf("read v50 request_events max seq: %w", err)
	}
	highWater := max(prevSeq, maxRowSeq)
	if _, err := tx.ExecContext(ctx, `
ALTER TABLE request_events RENAME TO request_events_v49;
DROP INDEX IF EXISTS request_events_request_seq;
DROP INDEX IF EXISTS request_events_project_seq;
`+requestEventsV50Schema+`
INSERT INTO request_events(seq,event_id,request_id,project_id,kind,occurred_at,record)
 SELECT seq,event_id,request_id,project_id,kind,occurred_at,record FROM request_events_v49 ORDER BY seq;
DROP TABLE request_events_v49;
`); err != nil {
		return fmt.Errorf("upgrade v50 request_events table: %w", err)
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM sqlite_sequence WHERE name='request_events'"); err != nil {
		return fmt.Errorf("reset v50 request_events sqlite_sequence: %w", err)
	}
	if highWater > 0 {
		if _, err := tx.ExecContext(ctx, "INSERT INTO sqlite_sequence(name, seq) VALUES('request_events', ?)", highWater); err != nil {
			return fmt.Errorf("restore v50 request_events sqlite_sequence: %w", err)
		}
	}
	return nil
}

func upgradeFlowUnitsV50(ctx context.Context, tx *sql.Tx) error {
	var fuDDL string
	if err := tx.QueryRowContext(ctx, "SELECT coalesce(sql,'') FROM sqlite_master WHERE type='table' AND name='flow_units'").Scan(&fuDDL); err != nil {
		return fmt.Errorf("read v50 flow_units ddl: %w", err)
	}
	if strings.Contains(fuDDL, "delivered_revision = '' OR length(delivered_revision) IN (40, 64)") {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `
ALTER TABLE flow_units RENAME TO flow_units_v49;
DROP INDEX IF EXISTS flow_units_project_arrived;
DROP INDEX IF EXISTS flow_units_project_committed;
DROP INDEX IF EXISTS flow_units_project_delivered;
DROP INDEX IF EXISTS flow_units_project_outcome;
DROP INDEX IF EXISTS flow_units_current_request;
`+flowUnitsV50Schema+`
INSERT INTO flow_units(
 id,project_id,boundary,target_branch,arrived_at,committed_at,current_attempt_seq,current_request_id,
 outcome,delivery_source,delivered_at,delivered_recorded_at,delivered_request_id,delivered_revision,
 delivered_target_branch,delivered_target_revision,cancelled_at,cancelled_request_id,cancelled_reason,
 created_at,updated_at
)
SELECT
 id,project_id,boundary,target_branch,arrived_at,committed_at,current_attempt_seq,current_request_id,
 outcome,delivery_source,delivered_at,delivered_recorded_at,delivered_request_id,delivered_revision,
 delivered_target_branch,delivered_target_revision,cancelled_at,cancelled_request_id,cancelled_reason,
 created_at,updated_at
FROM flow_units_v49;
DROP TABLE flow_units_v49;
`); err != nil {
		return fmt.Errorf("upgrade v50 flow_units table: %w", err)
	}
	return nil
}

func requireV50SchemaTx(ctx context.Context, tx *sql.Tx) error {
	if err := requireSchemaQueries(ctx, tx, v50SchemaQueries, "invalid v50 task_result schema"); err != nil {
		return err
	}
	var evDDL string
	if err := tx.QueryRowContext(ctx, "SELECT coalesce(sql,'') FROM sqlite_master WHERE type='table' AND name='request_events'").Scan(&evDDL); err != nil {
		return errors.New("invalid v50 request_events schema")
	}
	if !strings.Contains(evDDL, "'card_result_accepted'") || !strings.Contains(evDDL, "'card_delivery_updated'") {
		return errors.New("invalid v50 request_events schema")
	}
	var fuDDL string
	if err := tx.QueryRowContext(ctx, "SELECT coalesce(sql,'') FROM sqlite_master WHERE type='table' AND name='flow_units'").Scan(&fuDDL); err != nil {
		return errors.New("invalid v50 flow_units schema")
	}
	if !strings.Contains(fuDDL, "delivered_revision = '' OR length(delivered_revision) IN (40, 64)") {
		return errors.New("invalid v50 flow_units schema")
	}
	var trigCount int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type='trigger' AND name IN ('card_results_no_update','card_results_no_delete')`).Scan(&trigCount); err != nil || trigCount != 2 {
		return errors.New("invalid v50 card_results immutability triggers")
	}
	var perCardIdx int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type='index' AND name IN ('candidate_commit_intents_one_open_per_card','request_tech_ops_one_active_per_card','card_deliveries_one_open','card_deliveries_one_succeeded_per_version')`).Scan(&perCardIdx); err != nil || perCardIdx != 4 {
		return errors.New("invalid v50 per-card concurrency unique indexes")
	}
	return nil
}
