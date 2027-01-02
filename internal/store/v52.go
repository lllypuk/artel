package store

import (
	"context"
	"database/sql"
	"fmt"
)

var v52SchemaQueries = []string{
	`SELECT stop_id,prior_head_revision,context_json,clear_strategy FROM card_review_repeat_stops LIMIT 0`,
	`SELECT id,request_id,card_id,rework_card_version,prior_review_id,prior_finding_id,criterion,mechanism,effect,created_at FROM card_rework_cause_links LIMIT 0`,
}

func migrateV52(ctx context.Context, tx *sql.Tx, version int) error {
	if version < 52 {
		for _, col := range []struct {
			name string
			ddl  string
		}{
			{"prior_head_revision", `ALTER TABLE card_review_repeat_stops ADD COLUMN prior_head_revision TEXT NOT NULL DEFAULT ''`},
			{"context_json", `ALTER TABLE card_review_repeat_stops ADD COLUMN context_json TEXT NOT NULL DEFAULT '{}'`},
			{"clear_strategy", `ALTER TABLE card_review_repeat_stops ADD COLUMN clear_strategy TEXT NOT NULL DEFAULT ''`},
		} {
			ok, err := hasColumn(ctx, tx, "card_review_repeat_stops", col.name)
			if err != nil {
				return fmt.Errorf("check card_review_repeat_stops.%s: %w", col.name, err)
			}
			if !ok {
				if _, err := tx.ExecContext(ctx, col.ddl); err != nil {
					return fmt.Errorf("add card_review_repeat_stops.%s: %w", col.name, err)
				}
			}
		}
		if _, err := tx.ExecContext(ctx, v52Schema); err != nil {
			return fmt.Errorf("create v52 card_rework_cause_links schema: %w", err)
		}
		if _, err := tx.ExecContext(ctx, "PRAGMA user_version=52;"); err != nil {
			return fmt.Errorf("set schema version 52: %w", err)
		}
	}
	return requireSchemaQueries(ctx, tx, v52SchemaQueries, "invalid v52 mvp repeat-cause schema")
}
