package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/lllypuk/artel/internal/domain"
)

var v46SchemaQueries = []string{
	"SELECT short_id,request_id,card_id FROM request_numbers LIMIT 0",
}

func migrateV46(ctx context.Context, tx *sql.Tx, version int) error {
	if version < 46 {
		if err := upgradeRequestNumbersV46Tx(ctx, tx); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "PRAGMA user_version=46;"); err != nil {
			return fmt.Errorf("set schema version 46: %w", err)
		}
	}
	return requireV46SchemaTx(ctx, tx)
}

func upgradeRequestNumbersV46Tx(ctx context.Context, tx *sql.Tx) error {
	hasCardCol, err := hasColumn(ctx, tx, "request_numbers", "card_id")
	if err != nil {
		return err
	}
	var oldSeq int64
	if err := tx.QueryRowContext(ctx, `SELECT coalesce(max(s), 0) FROM (
 SELECT seq AS s FROM sqlite_sequence WHERE name='request_numbers'
 UNION ALL
 SELECT coalesce(max(short_id), 0) AS s FROM request_numbers
)`).Scan(&oldSeq); err != nil {
		return fmt.Errorf("read v46 request_numbers sequence: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
ALTER TABLE request_numbers RENAME TO request_numbers_v45;
DROP INDEX IF EXISTS request_numbers_request_id_idx;
DROP INDEX IF EXISTS request_numbers_card_id_idx;
`+v46Schema); err != nil {
		return fmt.Errorf("rebuild v46 request_numbers schema: %w", err)
	}
	var hasOldRows bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM request_numbers_v45)`).Scan(&hasOldRows); err != nil {
		return fmt.Errorf("check v45 request_numbers rows: %w", err)
	}
	if hasOldRows {
		copySQL := `INSERT INTO request_numbers(short_id, request_id)
 SELECT short_id, request_id FROM request_numbers_v45 ORDER BY short_id ASC`
		if hasCardCol {
			copySQL = `INSERT INTO request_numbers(short_id, request_id, card_id)
 SELECT short_id, request_id, card_id FROM request_numbers_v45 ORDER BY short_id ASC`
		}
		if _, err := tx.ExecContext(ctx, copySQL); err != nil {
			return fmt.Errorf("copy v46 request_numbers rows: %w", err)
		}
	}
	if _, err := tx.ExecContext(ctx, `DROP TABLE request_numbers_v45`); err != nil {
		return fmt.Errorf("drop v45 request_numbers staging table: %w", err)
	}
	if oldSeq > 0 {
		if _, err := tx.ExecContext(ctx, `DELETE FROM sqlite_sequence WHERE name='request_numbers'`); err != nil {
			return fmt.Errorf("reset v46 request_numbers sequence: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO sqlite_sequence(name, seq) VALUES('request_numbers', ?)`, oldSeq); err != nil {
			return fmt.Errorf("restore v46 request_numbers sequence: %w", err)
		}
	}
	return backfillV46CardNumbersTx(ctx, tx)
}

func backfillV46CardNumbersTx(ctx context.Context, tx *sql.Tx) error {
	// Backfill existing non-direct request_cards strictly once during v46
	// upgrade in deterministic creation order (rowid ASC). Hidden 1:1 internal
	// cards of direct-mode requests share their parent request #N instead of
	// allocating a second number. Skip the INSERT when no eligible cards exist
	// so an empty DB does not create a sqlite_sequence row.
	const eligibleCardsWhere = `FROM request_cards c
JOIN work_requests r ON r.id = c.request_id
WHERE NOT EXISTS (SELECT 1 FROM request_numbers rn WHERE rn.card_id = c.id)
  AND NOT (
    coalesce(r.execution_mode, 'coordinator') = 'direct'
    AND (SELECT count(*) FROM request_cards c2 WHERE c2.request_id = c.request_id) = 1
  )`
	var hasEligibleCards bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 `+eligibleCardsWhere+`)`).Scan(&hasEligibleCards); err != nil {
		return fmt.Errorf("check v46 card short numbers backfill: %w", err)
	}
	if !hasEligibleCards {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO request_numbers(card_id)
SELECT c.id `+eligibleCardsWhere+` ORDER BY c.rowid ASC`); err != nil {
		return fmt.Errorf("backfill v46 card short numbers: %w", err)
	}
	return nil
}

func requireV46SchemaTx(ctx context.Context, tx *sql.Tx) error {
	if err := requireSchemaQueries(ctx, tx, v46SchemaQueries, "invalid v46 unified request/card numbers schema"); err != nil {
		return err
	}
	if err := requireV46RequestNumbersTableSQL(ctx, tx); err != nil {
		return err
	}
	if err := requireV46RequestNumbersForeignKeys(ctx, tx); err != nil {
		return err
	}
	return requireV46RequestNumbersIndexes(ctx, tx)
}

func normalizeSQLForCheck(raw string) string {
	return strings.Join(strings.Fields(strings.ToUpper(raw)), " ")
}

func requireV46RequestNumbersTableSQL(ctx context.Context, tx *sql.Tx) error {
	var tableSQL string
	err := tx.QueryRowContext(ctx, `SELECT coalesce(sql,'') FROM sqlite_master WHERE type='table' AND name='request_numbers'`).Scan(&tableSQL)
	if err != nil {
		return errors.New("invalid v46 unified request/card numbers schema")
	}
	norm := normalizeSQLForCheck(tableSQL)
	if !strings.Contains(norm, "AUTOINCREMENT") ||
		!strings.Contains(norm, "CHECK") ||
		!strings.Contains(norm, "REQUEST_ID IS NOT NULL AND CARD_ID IS NULL") ||
		!strings.Contains(norm, "REQUEST_ID IS NULL AND CARD_ID IS NOT NULL") {
		return errors.New("invalid v46 unified request/card numbers schema")
	}
	return nil
}

func requireV46RequestNumbersForeignKeys(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx, `SELECT "table", "from", "to" FROM pragma_foreign_key_list('request_numbers')`)
	if err != nil {
		return errors.New("invalid v46 unified request/card numbers schema")
	}
	defer func() { _ = rows.Close() }()
	var hasReqFK, hasCardFK bool
	for rows.Next() {
		var tbl, fromCol, toCol string
		if err := rows.Scan(&tbl, &fromCol, &toCol); err != nil {
			return errors.New("invalid v46 unified request/card numbers schema")
		}
		if tbl == "work_requests" && fromCol == "request_id" && toCol == "id" {
			hasReqFK = true
		}
		if tbl == "request_cards" && fromCol == "card_id" && toCol == "id" {
			hasCardFK = true
		}
	}
	if rows.Err() != nil || !hasReqFK || !hasCardFK {
		return errors.New("invalid v46 unified request/card numbers schema")
	}
	return nil
}

func requireV46RequestNumbersIndexes(ctx context.Context, tx *sql.Tx) error {
	specs := []struct {
		name      string
		col       string
		predicate string
		infoSQL   string
	}{
		{
			name:      "request_numbers_request_id_idx",
			col:       "request_id",
			predicate: "REQUEST_ID IS NOT NULL",
			infoSQL:   `SELECT name FROM pragma_index_info('request_numbers_request_id_idx')`,
		},
		{
			name:      "request_numbers_card_id_idx",
			col:       "card_id",
			predicate: "CARD_ID IS NOT NULL",
			infoSQL:   `SELECT name FROM pragma_index_info('request_numbers_card_id_idx')`,
		},
	}
	for _, sp := range specs {
		var uniqueFlag, partialFlag int
		var idxSQL string
		err := tx.QueryRowContext(ctx, `SELECT il."unique", il.partial, coalesce(sm.sql,'')
 FROM pragma_index_list('request_numbers') il
 JOIN sqlite_master sm ON sm.type='index' AND sm.tbl_name='request_numbers' AND sm.name=il.name
 WHERE il.name=?`, sp.name).Scan(&uniqueFlag, &partialFlag, &idxSQL)
		if err != nil || uniqueFlag != 1 || partialFlag != 1 {
			return errors.New("invalid v46 unified request/card numbers schema")
		}
		norm := normalizeSQLForCheck(idxSQL)
		if !strings.Contains(norm, "WHERE "+sp.predicate) {
			return errors.New("invalid v46 unified request/card numbers schema")
		}
		if err := requireSingleIndexColumnTx(ctx, tx, sp.infoSQL, sp.col); err != nil {
			return err
		}
	}
	return nil
}

func requireSingleIndexColumnTx(ctx context.Context, tx *sql.Tx, query, wantCol string) error {
	rows, err := tx.QueryContext(ctx, query)
	if err != nil {
		return errors.New("invalid v46 unified request/card numbers schema")
	}
	defer func() { _ = rows.Close() }()
	var cols []string
	for rows.Next() {
		var col string
		if err := rows.Scan(&col); err != nil {
			return errors.New("invalid v46 unified request/card numbers schema")
		}
		cols = append(cols, col)
	}
	if rows.Err() != nil || len(cols) != 1 || cols[0] != wantCol {
		return errors.New("invalid v46 unified request/card numbers schema")
	}
	return nil
}

func hasCardNumbersColumnTx(ctx context.Context, tx *sql.Tx) (bool, error) {
	hasTbl, err := hasTable(ctx, tx, "request_numbers")
	if err != nil || !hasTbl {
		return false, err
	}
	return hasColumn(ctx, tx, "request_numbers", "card_id")
}

func allocateCardNumberTx(ctx context.Context, tx *sql.Tx, cardID string) (int64, error) {
	ok, err := hasCardNumbersColumnTx(ctx, tx)
	if err != nil || !ok {
		return 0, err
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO request_numbers(card_id) VALUES(?)`, cardID)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func lookupCardNumberTx(ctx context.Context, tx *sql.Tx, cardID string) (int64, error) {
	ok, err := hasCardNumbersColumnTx(ctx, tx)
	if err != nil || !ok {
		return 0, err
	}
	var shortID int64
	err = tx.QueryRowContext(ctx, `SELECT short_id FROM request_numbers WHERE card_id=?`, cardID).Scan(&shortID)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return shortID, err
}

func loadCardNumbersMapTx(ctx context.Context, tx *sql.Tx, cardIDs []string) (map[string]int64, error) {
	out := make(map[string]int64, len(cardIDs))
	if len(cardIDs) == 0 {
		return out, nil
	}
	ok, err := hasCardNumbersColumnTx(ctx, tx)
	if err != nil || !ok {
		return out, err
	}
	err = forEachIDChunk(cardIDs, func(chunk []string) error {
		inSQL, args := sqlInClause(chunk)
		// #nosec G202 -- inSQL consists strictly of parameter placeholders.
		rows, err := tx.QueryContext(ctx, `SELECT card_id, short_id FROM request_numbers WHERE card_id IN `+inSQL, args...)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var id string
			var num int64
			if err := rows.Scan(&id, &num); err != nil {
				return err
			}
			out[id] = num
		}
		return rows.Err()
	})
	return out, err
}

// LookupRequestByNumber resolves a stable positive short_id from the unified
// request_numbers sequence to either a work request or a card (along with its
// parent request identity and state).
func (s *Store) LookupRequestByNumber(ctx context.Context, shortID int64) (domain.RequestNumberLookup, error) {
	if shortID <= 0 {
		return domain.RequestNumberLookup{}, domain.Invalid("short_id must be a positive integer")
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return domain.RequestNumberLookup{}, err
	}
	defer func() { _ = tx.Rollback() }()

	hasCardCol, err := hasCardNumbersColumnTx(ctx, tx)
	if err != nil {
		return domain.RequestNumberLookup{}, err
	}
	var reqID, cardID string
	if hasCardCol {
		err = tx.QueryRowContext(ctx, `SELECT coalesce(request_id,''), coalesce(card_id,'')
 FROM request_numbers WHERE short_id=?`, shortID).Scan(&reqID, &cardID)
	} else {
		err = tx.QueryRowContext(ctx, `SELECT coalesce(request_id,'')
 FROM request_numbers WHERE short_id=?`, shortID).Scan(&reqID)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return domain.RequestNumberLookup{}, &domain.Error{Code: "not_found", Message: "request not found"}
	}
	if err != nil {
		return domain.RequestNumberLookup{}, err
	}

	var out domain.RequestNumberLookup
	switch {
	case reqID != "":
		out = domain.RequestNumberLookup{
			ShortID:        shortID,
			Kind:           domain.RequestNumberKindRequest,
			RequestShortID: shortID,
		}
		err = tx.QueryRowContext(ctx, `SELECT r.id, r.project_id, coalesce(json_extract(r.record,'$.state'),'')
 FROM work_requests r WHERE r.id=?`, reqID).Scan(&out.RequestID, &out.ProjectID, &out.State)
	case cardID != "":
		out = domain.RequestNumberLookup{
			ShortID: shortID,
			Kind:    domain.RequestNumberKindCard,
			CardID:  cardID,
		}
		err = tx.QueryRowContext(ctx, `SELECT c.request_id,
 coalesce(json_extract(c.record,'$.title'),''),
 coalesce(json_extract(c.record,'$.state'),''),
 r.project_id,
 coalesce(json_extract(r.record,'$.state'),''),
 coalesce(prn.short_id, 0)
 FROM request_cards c
 JOIN work_requests r ON r.id=c.request_id
 LEFT JOIN request_numbers prn ON prn.request_id=r.id
 WHERE c.id=?`, cardID).Scan(&out.RequestID, &out.CardTitle, &out.CardStage, &out.ProjectID, &out.State, &out.RequestShortID)
	default:
		return domain.RequestNumberLookup{}, &domain.Error{Code: "not_found", Message: "request not found"}
	}
	if errors.Is(err, sql.ErrNoRows) {
		return domain.RequestNumberLookup{}, &domain.Error{Code: "not_found", Message: "request not found"}
	}
	if err != nil {
		return domain.RequestNumberLookup{}, err
	}
	if out.Kind == domain.RequestNumberKindCard && out.RequestShortID <= 0 {
		return domain.RequestNumberLookup{}, errors.New("inconsistent card short number without parent request number")
	}
	return out, tx.Commit()
}
