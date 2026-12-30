package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

var v48SchemaQueries = []string{
	"SELECT id,request_id,grant_no,extra_rounds,target_revision,expected_block_event_id,expected_review_id,reason,granted_by,review_id,granted_at FROM request_review_grants LIMIT 0",
}

func migrateV48(ctx context.Context, tx *sql.Tx, version int) error {
	if version < 48 {
		if _, err := tx.ExecContext(ctx, v48Schema); err != nil {
			return fmt.Errorf("create v48 request_review_grants schema: %w", err)
		}
		if _, err := tx.ExecContext(ctx, "PRAGMA user_version=48;"); err != nil {
			return fmt.Errorf("set schema version 48: %w", err)
		}
	}
	return requireV48SchemaTx(ctx, tx)
}

func requireV48SchemaTx(ctx context.Context, tx *sql.Tx) error {
	if err := requireSchemaQueries(ctx, tx, v48SchemaQueries, "invalid v48 review grants schema"); err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT "table", "from", "to" FROM pragma_foreign_key_list('request_review_grants')`)
	if err != nil {
		return errors.New("invalid v48 review grants schema")
	}
	defer func() { _ = rows.Close() }()
	var hasReqFK bool
	for rows.Next() {
		var tbl, fromCol, toCol string
		if err := rows.Scan(&tbl, &fromCol, &toCol); err != nil {
			return errors.New("invalid v48 review grants schema")
		}
		if tbl == "work_requests" && fromCol == "request_id" && toCol == "id" {
			hasReqFK = true
		}
	}
	if rows.Err() != nil || !hasReqFK {
		return errors.New("invalid v48 review grants schema")
	}
	return nil
}
