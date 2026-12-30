package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

var v47SchemaQueries = []string{
	"SELECT consumer,event_id,event_seq,request_id,project_id,kind,delivery_ref,confirmed_at FROM request_event_deliveries LIMIT 0",
	"SELECT max_rounds FROM request_reviews LIMIT 0",
}

func migrateV47(ctx context.Context, tx *sql.Tx, version int) error {
	if version < 47 {
		if _, err := tx.ExecContext(ctx, v47Schema); err != nil {
			return fmt.Errorf("create v47 request_event_deliveries schema: %w", err)
		}
		hasMaxRounds, err := hasColumn(ctx, tx, "request_reviews", "max_rounds")
		if err != nil {
			return fmt.Errorf("check v47 request_reviews.max_rounds: %w", err)
		}
		if !hasMaxRounds {
			if _, err := tx.ExecContext(ctx, "ALTER TABLE request_reviews ADD COLUMN max_rounds INTEGER NOT NULL DEFAULT 0"); err != nil {
				return fmt.Errorf("add v47 request_reviews.max_rounds: %w", err)
			}
		}
		if _, err := tx.ExecContext(ctx, "PRAGMA user_version=47;"); err != nil {
			return fmt.Errorf("set schema version 47: %w", err)
		}
	}
	return requireV47SchemaTx(ctx, tx)
}

func requireV47SchemaTx(ctx context.Context, tx *sql.Tx) error {
	if err := requireSchemaQueries(ctx, tx, v47SchemaQueries, "invalid v47 event deliveries schema"); err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT "table", "from", "to" FROM pragma_foreign_key_list('request_event_deliveries')`)
	if err != nil {
		return errors.New("invalid v47 event deliveries schema")
	}
	defer func() { _ = rows.Close() }()
	var hasReqFK, hasProjFK bool
	for rows.Next() {
		var tbl, fromCol, toCol string
		if err := rows.Scan(&tbl, &fromCol, &toCol); err != nil {
			return errors.New("invalid v47 event deliveries schema")
		}
		switch {
		case tbl == "work_requests" && fromCol == "request_id" && toCol == "id":
			hasReqFK = true
		case tbl == "projects" && fromCol == "project_id" && toCol == "id":
			hasProjFK = true
		}
	}
	if rows.Err() != nil || !hasReqFK || !hasProjFK {
		return errors.New("invalid v47 event deliveries schema")
	}
	return nil
}
