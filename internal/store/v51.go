package store

import (
	"context"
	"database/sql"
	"fmt"
)

var v51SchemaQueries = []string{
	`SELECT stop_id,request_id,card_id,review_id,prior_review_id,result_version,prior_result_version,head_revision,state,fingerprint_version,cause_keys_json,cause_summary,matched_findings_json,verified_controls_json,gating_count,findings_truncated,next_step,block_event_id,created_at,cleared_at,cleared_by,clear_reason FROM card_review_repeat_stops LIMIT 0`,
}

func migrateV51(ctx context.Context, tx *sql.Tx, version int) error {
	if version < 51 {
		if _, err := tx.ExecContext(ctx, v51Schema); err != nil {
			return fmt.Errorf("create v51 card_review_repeat_stops schema: %w", err)
		}
		if _, err := tx.ExecContext(ctx, "PRAGMA user_version=51;"); err != nil {
			return fmt.Errorf("set schema version 51: %w", err)
		}
	}
	return requireSchemaQueries(ctx, tx, v51SchemaQueries, "invalid v51 card_review_repeat_stops schema")
}
