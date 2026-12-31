package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/lllypuk/artel/internal/domain"
)

// Historical schema verification queries for legacy delivery-groups (v20) and
// merge-train (v42) tables. These tables remain non-destructively readable and
// migratable on existing SQLite databases without DROP TABLE migrations.
var deliveryGroupsSchemaQueries = []string{
	"SELECT project_id,default_mode,allowed_modes_json,version,updated_at FROM project_delivery_group_policies LIMIT 0",
	"SELECT seq,id,project_id,selection_kind,goal_id,goal,requested_mode,target_branch,source_project_root,source_repo_common_dir,decision_state,resolved_strategy,decision_source,decision_agent_label,decision_explanation,decided_at,version,created_at,updated_at FROM delivery_groups LIMIT 0",
	"SELECT group_id,request_id,position,depends_on_json,review_required FROM delivery_group_members LIMIT 0",
	"SELECT id,group_id,project_id,unit_key,merge_order,depends_on_units_json,target_branch,delivery_branch,base_revision,assembled_revision,assembly_state,assembly_kind,had_conflict,conflict_summary,base_changed,version,created_at,updated_at FROM delivery_units LIMIT 0",
	"SELECT unit_id,group_id,request_id,position,source_base_revision,source_verified_revision,source_branch,source_review_required,source_review_id FROM delivery_unit_members LIMIT 0",
	"SELECT seq,id,unit_id,base_revision,head_revision,checks_passed,checks_summary,review_passed,review_ref,created_at FROM delivery_unit_verifications LIMIT 0",
	"SELECT seq,id,group_id,unit_id,project_id,idempotency_key,request_path,request_hash,action,target_branch,delivery_branch,base_revision,assembled_revision,state,version,attempt_count,active_attempt_id,project_policy_version,external_ref,outcome_summary,unknown_reason,failure_reason,resolution,resolution_reason,created_at,updated_at,finished_at,resolved_at FROM delivery_unit_deliveries LIMIT 0",
	"SELECT id,delivery_id,attempt_number,state,external_ref,failure_reason,unknown_reason,started_at,finished_at,resolution,resolved_at FROM delivery_unit_delivery_attempts LIMIT 0",
	"SELECT unit_id,group_id,delivery_branch,operation,previous_revision,target_revision,updated_at FROM delivery_unit_ref_intents LIMIT 0",
}

var mergeTrainSchemaQueries = []string{
	"SELECT seq,id,project_id,repo_queue_key,source_project_root,source_repo_common_dir,target_branch,delivery_group_id,delivery_unit_id,initial_request_id,current_request_id,revision_seq,approval_version,depends_on_json,plan_final_check_profile,review_required,state,wait_reason,block_reason,stale_reason,delivery_branch,candidate_gen,base_revision,source_request_revision,assembled_revision,checks_passed,checks_summary,review_passed,review_ref,epic_check_required,epic_check_passed,epic_check_summary,epic_review_passed,epic_review_ref,mr_id,mr_iid,mr_url,mr_state,mr_base_revision,mr_head_revision,ci_status,ci_base_revision,ci_head_revision,ci_summary,merged_revision,merged_at,local_checks_ms,review_ms,ci_ms,queue_wait_ms,queue_wait_started_at,ci_started_at,version,enqueued_at,created_at,updated_at FROM merge_train_items LIMIT 0",
	"SELECT id,item_id,attempt_number,candidate_gen,request_id,approval_version,base_revision,source_request_revision,assembled_revision,outcome,checks_passed,checks_summary,review_passed,review_ref,epic_check_ran,epic_check_passed,epic_check_summary,epic_review_passed,epic_review_ref,ci_status,ci_summary,invalidated_reason,local_checks_ms,review_ms,ci_ms,started_at,finished_at FROM merge_train_attempts LIMIT 0",
	"SELECT seq,id,item_id,project_id,action,intent_key,candidate_gen,state,expected_base_revision,expected_head_revision,mr_id,mr_iid,mr_url,external_ref,merged_revision,outcome_summary,unknown_reason,failure_reason,resolution,resolution_reason,version,started_at,finished_at,resolved_at FROM merge_train_intents LIMIT 0",
	"SELECT item_id,request_id,revision_seq,attached_at FROM merge_train_revisions LIMIT 0",
	"SELECT item_id,delivery_branch,operation,previous_revision,target_revision,updated_at FROM merge_train_ref_intents LIMIT 0",
}

func migrateDeliveryGroups(ctx context.Context, tx *sql.Tx, version int) error {
	if version < 20 {
		if _, err := tx.ExecContext(ctx, deliveryGroupsSchema); err != nil {
			return fmt.Errorf("upgrade delivery groups schema: %w", err)
		}
	}
	if err := ensureDeliveryGroupColumnsTx(ctx, tx); err != nil {
		return err
	}
	if err := ensureDeliveryUnitRefIntentsTableTx(ctx, tx); err != nil {
		return err
	}
	if version < schemaVersion {
		if err := backfillDeliveryGroupMigrationsTx(ctx, tx); err != nil {
			return err
		}
	}
	return requireSchemaQueries(ctx, tx, deliveryGroupsSchemaQueries, "invalid delivery groups schema")
}

func ensureDeliveryGroupColumnsTx(ctx context.Context, tx *sql.Tx) error {
	cols := []struct {
		table, column, ddl string
	}{
		{"delivery_groups", "goal_id", "ALTER TABLE delivery_groups ADD COLUMN goal_id TEXT NOT NULL DEFAULT ''"},
		{"delivery_groups", "source_project_root", "ALTER TABLE delivery_groups ADD COLUMN source_project_root TEXT NOT NULL DEFAULT ''"},
		{"delivery_groups", "source_repo_common_dir", "ALTER TABLE delivery_groups ADD COLUMN source_repo_common_dir TEXT NOT NULL DEFAULT ''"},
		{"delivery_group_members", "review_required", "ALTER TABLE delivery_group_members ADD COLUMN review_required INTEGER NOT NULL DEFAULT 0 CHECK(review_required IN (0,1))"},
	}
	for _, c := range cols {
		ok, err := hasColumn(ctx, tx, c.table, c.column)
		if err != nil {
			return err
		}
		if !ok {
			if _, err := tx.ExecContext(ctx, c.ddl); err != nil {
				return fmt.Errorf("upgrade %s.%s: %w", c.table, c.column, err)
			}
		}
	}
	return nil
}

func ensureDeliveryUnitRefIntentsTableTx(ctx context.Context, tx *sql.Tx) error {
	hasIntents, err := hasTable(ctx, tx, "delivery_unit_ref_intents")
	if err != nil || hasIntents {
		return err
	}
	_, err = tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS delivery_unit_ref_intents (
 unit_id TEXT PRIMARY KEY REFERENCES delivery_units(id),
 group_id TEXT NOT NULL REFERENCES delivery_groups(id),
 delivery_branch TEXT NOT NULL,
 operation TEXT NOT NULL CHECK(operation IN ('publish','delete')),
 previous_revision TEXT NOT NULL DEFAULT '',
 target_revision TEXT NOT NULL DEFAULT '',
 updated_at TEXT NOT NULL
)`)
	if err != nil {
		return fmt.Errorf("upgrade delivery_unit_ref_intents: %w", err)
	}
	return nil
}

func backfillDeliveryGroupMigrationsTx(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, `UPDATE delivery_group_members
 SET review_required=1
 WHERE review_required=0 AND (
  EXISTS (SELECT 1 FROM delivery_unit_members um WHERE um.group_id=delivery_group_members.group_id AND um.request_id=delivery_group_members.request_id AND um.source_review_required=1)
  OR EXISTS (SELECT 1 FROM work_requests r WHERE r.id=delivery_group_members.request_id AND r.review_required=1)
 )`); err != nil {
		return fmt.Errorf("backfill delivery_group_members.review_required: %w", err)
	}
	rows, err := tx.QueryContext(ctx, "SELECT id,project_id FROM delivery_groups WHERE source_project_root=''")
	if err != nil {
		return err
	}
	type pendingGroup struct{ id, projectID string }
	var groups []pendingGroup
	for rows.Next() {
		var g pendingGroup
		if err := rows.Scan(&g.id, &g.projectID); err != nil {
			_ = rows.Close()
			return err
		}
		groups = append(groups, g)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, g := range groups {
		reqIDs, err := loadLegacyDeliveryGroupMemberIDsTx(ctx, tx, g.id)
		if err != nil || len(reqIDs) == 0 {
			continue
		}
		root, commonDir, err := resolveLegacyMembersRepoBindingTx(ctx, tx, g.projectID, reqIDs)
		if err != nil || root == "" {
			continue
		}
		if _, err := tx.ExecContext(ctx, `UPDATE delivery_groups
 SET source_project_root=?, source_repo_common_dir=?
 WHERE id=? AND source_project_root=''`, root, commonDir, g.id); err != nil {
			return fmt.Errorf("backfill delivery_groups repo binding: %w", err)
		}
	}
	return nil
}

func loadLegacyDeliveryGroupMemberIDsTx(ctx context.Context, tx *sql.Tx, groupID string) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT request_id
 FROM delivery_group_members WHERE group_id=? ORDER BY position ASC`, groupID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var reqID string
		if err := rows.Scan(&reqID); err != nil {
			return nil, err
		}
		out = append(out, reqID)
	}
	return out, rows.Err()
}

func resolveLegacyMembersRepoBindingTx(ctx context.Context, tx *sql.Tx, projectID string, reqIDs []string) (projectRoot, repoCommonDir string, err error) {
	var fallbackProjectRoot string
	if err := tx.QueryRowContext(ctx, "SELECT root_path FROM projects WHERE id=?", projectID).Scan(&fallbackProjectRoot); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", "", &domain.Error{Code: "not_found", Message: "project not found"}
		}
		return "", "", err
	}
	var commonRoot, commonDir string
	for _, reqID := range reqIDs {
		root, dir, err := resolveSingleLegacyMemberRepoBindingTx(ctx, tx, reqID, fallbackProjectRoot)
		if err != nil {
			return "", "", err
		}
		if commonRoot == "" {
			commonRoot = root
		} else if commonRoot != root {
			return "", "", domain.Conflict("delivery group members belong to different source repositories")
		}
		if dir != "" {
			if commonDir == "" {
				commonDir = dir
			} else if commonDir != dir {
				return "", "", domain.Conflict("delivery group members have incompatible source repository identities")
			}
		}
	}
	return commonRoot, commonDir, nil
}

func resolveSingleLegacyMemberRepoBindingTx(ctx context.Context, tx *sql.Tx, requestID, fallbackProjectRoot string) (projectRoot, repoCommonDir string, err error) {
	ws, hasWS, err := loadRequestWorkspace(ctx, tx, requestID)
	if err != nil {
		return "", "", err
	}
	var queuedWorkspace string
	if hasQueue, qErr := hasTable(ctx, tx, "acp_request_queue"); qErr != nil {
		return "", "", qErr
	} else if hasQueue {
		scanErr := tx.QueryRowContext(ctx, "SELECT workspace FROM acp_request_queue WHERE request_id=?", requestID).Scan(&queuedWorkspace)
		if scanErr != nil && !errors.Is(scanErr, sql.ErrNoRows) {
			return "", "", scanErr
		}
	}
	if hasWS {
		if ws.ProjectRoot == "" || ws.RepoCommonDir == "" {
			return "", "", domain.Conflict("delivery group member has incomplete source repository binding")
		}
		if queuedWorkspace != "" && queuedWorkspace != ws.ProjectRoot {
			return "", "", domain.Conflict("delivery group member workspace does not match its queued repository binding")
		}
		return ws.ProjectRoot, ws.RepoCommonDir, nil
	}
	if queuedWorkspace != "" {
		return queuedWorkspace, "", nil
	}
	return fallbackProjectRoot, "", nil
}

func migrateMergeTrainV42(ctx context.Context, tx *sql.Tx, version int) error {
	if version < 42 {
		if _, err := tx.ExecContext(ctx, v42Schema); err != nil {
			return fmt.Errorf("upgrade merge train schema v42: %w", err)
		}
	}
	return requireSchemaQueries(ctx, tx, mergeTrainSchemaQueries, "invalid merge train v42 schema")
}

// legacyFrozenMergeTrainTodoSQL matches an unstarted ('todo') work_request
// aliased as `r` that is permanently frozen because an uncancelled legacy
// merge_train_items row still declares predecessor dependencies for it.
const legacyFrozenMergeTrainTodoSQL = `(coalesce(json_extract(r.record,'$.state'),'')='todo'
 AND EXISTS (
  SELECT 1 FROM merge_train_items mti
  JOIN json_each(mti.depends_on_json) dep
  WHERE mti.current_request_id=r.id
   AND mti.state!='cancelled'
 ))`

// loadFrozenMergeTrainRequestIDsTx returns request IDs among ids that match
// legacyFrozenMergeTrainTodoSQL so Overview, Kanban, and Metrics projections
// stay aligned with eligibleACP and never report permanently frozen legacy
// todo requests as ready_for_slot.
func loadFrozenMergeTrainRequestIDsTx(ctx context.Context, tx *sql.Tx, ids []string) (map[string]bool, error) {
	out := make(map[string]bool)
	if len(ids) == 0 {
		return out, nil
	}
	hasMT, err := hasTable(ctx, tx, "merge_train_items")
	if err != nil || !hasMT {
		return out, err
	}
	const chunkSize = 200
	for start := 0; start < len(ids); start += chunkSize {
		end := min(start+chunkSize, len(ids))
		inSQL, args := sqlInClause(ids[start:end])
		// #nosec G202 -- inSQL consists strictly of parameter placeholders "?,?".
		rows, err := tx.QueryContext(ctx,
			`SELECT r.id FROM work_requests r WHERE r.id IN `+inSQL+` AND `+legacyFrozenMergeTrainTodoSQL,
			args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var rid string
			if err := rows.Scan(&rid); err != nil {
				_ = rows.Close()
				return nil, err
			}
			out[rid] = true
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		if err := rows.Close(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

const legacyFrozenMergeTrainConflictMessage = "legacy request is permanently frozen due to historical merge train dependencies; merge-train contour has been removed"

// isFrozenLegacyMergeTrainTodoTx reports whether requestID is an unstarted
// ('todo') request permanently frozen by an uncancelled legacy merge_train_items
// row with predecessor dependencies.
func isFrozenLegacyMergeTrainTodoTx(ctx context.Context, tx *sql.Tx, requestID string) (bool, error) {
	var state string
	err := tx.QueryRowContext(ctx, "SELECT coalesce(json_extract(record,'$.state'),'') FROM work_requests WHERE id=?", requestID).Scan(&state)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if state != "todo" {
		return false, nil
	}
	return hasUnmergedMergeTrainDependenciesTx(ctx, tx, requestID)
}

// hasUnmergedMergeTrainDependenciesTx is a read-only fail-closed safety barrier
// for historical v49 databases: any unstarted legacy request linked to an
// uncancelled merge_train_items row with predecessor dependencies (whether
// unmerged or already merged, since merge-train predecessor base resolution was
// removed) must not wake or start automatically against the wrong base commit.
func hasUnmergedMergeTrainDependenciesTx(ctx context.Context, tx *sql.Tx, requestID string) (bool, error) {
	hasMT, err := hasTable(ctx, tx, "merge_train_items")
	if err != nil || !hasMT {
		return false, err
	}
	var count int
	err = tx.QueryRowContext(ctx, `SELECT count(*)
		FROM merge_train_items mti
		JOIN json_each(mti.depends_on_json) dep
		WHERE mti.current_request_id=? AND mti.state!='cancelled'`,
		requestID,
	).Scan(&count)
	return count > 0, err
}
