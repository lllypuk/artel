package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

const requestEventsV49Schema = `CREATE TABLE IF NOT EXISTS request_events (
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 event_id TEXT NOT NULL UNIQUE,
 request_id TEXT NOT NULL REFERENCES work_requests(id),
 project_id TEXT NOT NULL REFERENCES projects(id),
 kind TEXT NOT NULL CHECK(kind IN (
  'decision_requested','decision_answered','work_blocked','request_completed','card_done','request_closed_external',
  'plan_proposal_ready','plan_approved','plan_revision_requested','plan_rejected','plan_research_blocked',
  'review_candidate_ready'
 )),
 occurred_at TEXT NOT NULL,
 record TEXT NOT NULL CHECK(json_valid(record))
);
CREATE INDEX IF NOT EXISTS request_events_request_seq ON request_events(request_id, seq);
CREATE INDEX IF NOT EXISTS request_events_project_seq ON request_events(project_id, seq);`

var v49SchemaQueries = []string{
	"SELECT request_id,pause_id,review_id,mode,reason,paused_by,paused_at,updated_at FROM request_review_pauses LIMIT 0",
}

func migrateV49(ctx context.Context, tx *sql.Tx, version int) error {
	if version < 49 {
		if _, err := tx.ExecContext(ctx, v49Schema); err != nil {
			return fmt.Errorf("create v49 request_review_pauses schema: %w", err)
		}
		if err := upgradeRequestEventsV49(ctx, tx); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "PRAGMA user_version=49;"); err != nil {
			return fmt.Errorf("set schema version 49: %w", err)
		}
	}
	return requireV49SchemaTx(ctx, tx)
}

func upgradeRequestEventsV49(ctx context.Context, tx *sql.Tx) error {
	var prevSeq int64
	if err := tx.QueryRowContext(ctx, "SELECT coalesce((SELECT seq FROM sqlite_sequence WHERE name='request_events'), 0)").Scan(&prevSeq); err != nil {
		return fmt.Errorf("read v49 request_events sqlite_sequence: %w", err)
	}
	var maxRowSeq int64
	if err := tx.QueryRowContext(ctx, "SELECT coalesce(max(seq), 0) FROM request_events").Scan(&maxRowSeq); err != nil {
		return fmt.Errorf("read v49 request_events max seq: %w", err)
	}
	highWater := max(prevSeq, maxRowSeq)
	if _, err := tx.ExecContext(ctx, `
ALTER TABLE request_events RENAME TO request_events_v48;
DROP INDEX IF EXISTS request_events_request_seq;
DROP INDEX IF EXISTS request_events_project_seq;
`+requestEventsV49Schema+`
INSERT INTO request_events(seq,event_id,request_id,project_id,kind,occurred_at,record)
 SELECT seq,event_id,request_id,project_id,kind,occurred_at,record FROM request_events_v48 ORDER BY seq;
DROP TABLE request_events_v48;
`); err != nil {
		return fmt.Errorf("upgrade v49 request_events table: %w", err)
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM sqlite_sequence WHERE name='request_events'"); err != nil {
		return fmt.Errorf("reset v49 request_events sqlite_sequence: %w", err)
	}
	if highWater > 0 {
		if _, err := tx.ExecContext(ctx, "INSERT INTO sqlite_sequence(name, seq) VALUES('request_events', ?)", highWater); err != nil {
			return fmt.Errorf("restore v49 request_events sqlite_sequence: %w", err)
		}
	}
	return nil
}

func requireV49SchemaTx(ctx context.Context, tx *sql.Tx) error {
	if err := requireSchemaQueries(ctx, tx, v49SchemaQueries, "invalid v49 review pause schema"); err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT "table", "from", "to" FROM pragma_foreign_key_list('request_review_pauses')`)
	if err != nil {
		return errors.New("invalid v49 review pause schema")
	}
	defer func() { _ = rows.Close() }()
	var hasReqFK, hasRevFK bool
	for rows.Next() {
		var tbl, fromCol, toCol string
		if err := rows.Scan(&tbl, &fromCol, &toCol); err != nil {
			return errors.New("invalid v49 review pause schema")
		}
		switch {
		case tbl == "work_requests" && fromCol == "request_id" && toCol == "id":
			hasReqFK = true
		case tbl == "request_reviews" && fromCol == "review_id" && toCol == "id":
			hasRevFK = true
		}
	}
	if rows.Err() != nil || !hasReqFK || !hasRevFK {
		return errors.New("invalid v49 review pause schema")
	}
	var evDDL string
	if err := tx.QueryRowContext(ctx, "SELECT coalesce(sql,'') FROM sqlite_master WHERE type='table' AND name='request_events'").Scan(&evDDL); err != nil {
		return errors.New("invalid v49 request_events schema")
	}
	if !strings.Contains(evDDL, "'review_candidate_ready'") {
		return errors.New("invalid v49 request_events schema")
	}
	return nil
}
