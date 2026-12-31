package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

// closedAtUTCFormat is a fixed-width 9-digit fractional UTC timestamp so SQL
// lexical comparisons on work_requests.closed_at are exact to the nanosecond.
const (
	closedAtUTCFormat  = "2006-01-02T15:04:05.000000000Z"
	ClosedFilterAll    = "all"
	ClosedFilterRecent = "recent"
	RecentClosedWindow = 168 * time.Hour
)

func normalizeClosedFilter(raw string) (string, error) {
	switch raw {
	case "", ClosedFilterAll:
		return ClosedFilterAll, nil
	case ClosedFilterRecent:
		return ClosedFilterRecent, nil
	default:
		return "", domain.Invalid("closed filter must be recent or all")
	}
}

// recentClosedRequestPredicateTx builds the shared SQL visibility predicate for
// closed=recent on terminal work_requests (strictly before LIMIT+1, without
// joins that duplicate rows).
func recentClosedRequestPredicateTx(ctx context.Context, tx *sql.Tx, asOf time.Time) (string, []any, error) {
	hasClosedAt, err := hasColumn(ctx, tx, "work_requests", "closed_at")
	if err != nil || !hasClosedAt {
		return "", nil, err
	}
	cutoff := asOf.UTC().Add(-RecentClosedWindow).Format(closedAtUTCFormat)
	return `(r.closed_at = '' OR r.closed_at > ?)`, []any{cutoff}, nil
}

var v45SchemaQueries = []string{
	"SELECT closed_at FROM work_requests LIMIT 0",
	"SELECT short_id,request_id FROM request_numbers LIMIT 0",
	"SELECT id,request_id,block_event_id,participant,resolved_at,resolved_by,reason FROM request_block_resolutions LIMIT 0",
}

func normalizeClosedAtUTC(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	ts, err := time.Parse(time.RFC3339Nano, trimmed)
	if err != nil {
		return ""
	}
	return ts.UTC().Format(closedAtUTCFormat)
}

func extractRequestClosedAtUTC(req domain.Request) string {
	switch req.State {
	case "done":
		if req.Result != nil {
			return normalizeClosedAtUTC(req.Result.CreatedAt)
		}
	case domain.RequestClosedExternal:
		if req.ExternalClosure != nil {
			return normalizeClosedAtUTC(req.ExternalClosure.ClosedAt)
		}
	case domain.RequestPlanRejected:
		if req.PlanApproval != nil {
			return normalizeClosedAtUTC(req.PlanApproval.RejectedAt)
		}
	}
	return ""
}

func migrateV45(ctx context.Context, tx *sql.Tx, version int) error {
	if version < 45 {
		hasClosedAt, err := hasColumn(ctx, tx, "work_requests", "closed_at")
		if err != nil {
			return err
		}
		if !hasClosedAt {
			if _, err := tx.ExecContext(ctx, `ALTER TABLE work_requests ADD COLUMN closed_at TEXT NOT NULL DEFAULT ''`); err != nil {
				return fmt.Errorf("upgrade work_requests v45 closed_at: %w", err)
			}
		}
		if _, err := tx.ExecContext(ctx, v45Schema); err != nil {
			return fmt.Errorf("upgrade v45 schema: %w", err)
		}
		// Backfill request_numbers strictly once during v45 upgrade so subsequent
		// database reopens never advance sqlite_sequence via INSERT OR IGNORE.
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO request_numbers(request_id) SELECT id FROM work_requests ORDER BY rowid ASC`); err != nil {
			return fmt.Errorf("backfill v45 request_numbers: %w", err)
		}
		if err := backfillWorkRequestClosedAtTx(ctx, tx); err != nil {
			return err
		}
	}
	return requireSchemaQueries(ctx, tx, v45SchemaQueries, "invalid v45 request numbers, closed_at, and block resolutions schema")
}

func backfillWorkRequestClosedAtTx(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx, `SELECT id, record FROM work_requests
 WHERE closed_at=''
   AND json_extract(record,'$.state') IN ('done','closed_external','rejected')`)
	if err != nil {
		return fmt.Errorf("query v45 closed_at backfill: %w", err)
	}
	type updateRow struct {
		id       string
		closedAt string
	}
	var updates []updateRow
	for rows.Next() {
		var id string
		var raw []byte
		if err := rows.Scan(&id, &raw); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan v45 closed_at backfill: %w", err)
		}
		var req domain.Request
		if err := json.Unmarshal(raw, &req); err != nil {
			_ = rows.Close()
			return fmt.Errorf("decode v45 closed_at backfill %s: %w", id, err)
		}
		if closedAt := extractRequestClosedAtUTC(req); closedAt != "" {
			updates = append(updates, updateRow{id: id, closedAt: closedAt})
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("iterate v45 closed_at backfill: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close v45 closed_at backfill: %w", err)
	}
	for _, u := range updates {
		if _, err := tx.ExecContext(ctx, `UPDATE work_requests SET closed_at=? WHERE id=?`, u.closedAt, u.id); err != nil {
			return fmt.Errorf("update v45 closed_at %s: %w", u.id, err)
		}
	}
	return nil
}

func allocateRequestNumberTx(ctx context.Context, tx *sql.Tx, requestID string) (int64, error) {
	hasTbl, err := hasTable(ctx, tx, "request_numbers")
	if err != nil || !hasTbl {
		return 0, err
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO request_numbers(request_id) VALUES(?)`, requestID)
	if err != nil {
		return 0, err
	}
	shortID, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	return shortID, nil
}

func lookupRequestNumberTx(ctx context.Context, tx *sql.Tx, requestID string) (int64, error) {
	hasTbl, err := hasTable(ctx, tx, "request_numbers")
	if err != nil || !hasTbl {
		return 0, err
	}
	var shortID int64
	err = tx.QueryRowContext(ctx, `SELECT short_id FROM request_numbers WHERE request_id=?`, requestID).Scan(&shortID)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return shortID, err
}

func loadRequestNumbersMapTx(ctx context.Context, tx *sql.Tx, requestIDs []string) (map[string]int64, error) {
	out := make(map[string]int64, len(requestIDs))
	if len(requestIDs) == 0 {
		return out, nil
	}
	hasTbl, err := hasTable(ctx, tx, "request_numbers")
	if err != nil || !hasTbl {
		return out, err
	}
	inSQL, args := sqlInClause(requestIDs)
	// #nosec G202 -- inSQL consists strictly of parameter placeholders.
	rows, err := tx.QueryContext(ctx, `SELECT request_id, short_id FROM request_numbers WHERE request_id IN `+inSQL, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id string
		var num int64
		if err := rows.Scan(&id, &num); err != nil {
			return nil, err
		}
		out[id] = num
	}
	return out, rows.Err()
}

func recordRequestBlockResolutionTx(ctx context.Context, tx *sql.Tx, requestID, blockEventID, participant, resolvedAt, resolvedBy, reason string) error {
	if strings.TrimSpace(blockEventID) == "" || strings.TrimSpace(participant) == "" {
		return nil
	}
	hasTbl, err := hasTable(ctx, tx, "request_block_resolutions")
	if err != nil || !hasTbl {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT OR IGNORE INTO request_block_resolutions(
 id,request_id,block_event_id,participant,resolved_at,resolved_by,reason
) VALUES(?,?,?,?,?,?,?)`,
		uuid.NewV4().String(), requestID, blockEventID, participant, resolvedAt, resolvedBy, reason)
	return err
}

func attachRequestBlockResolutionsTx(ctx context.Context, tx *sql.Tx, projectID, requestID string, events map[string][]loadedBlockEvent) error {
	if len(events) == 0 {
		return nil
	}
	exists, err := hasTable(ctx, tx, "request_block_resolutions")
	if err != nil || !exists {
		return err
	}
	const base = `SELECT r.request_id, r.block_event_id, r.resolved_at
 FROM request_block_resolutions r
 JOIN work_requests w ON w.id=r.request_id`
	var rows *sql.Rows
	switch {
	case requestID != "":
		rows, err = tx.QueryContext(ctx, base+" WHERE r.request_id=?", requestID)
	case projectID != "":
		rows, err = tx.QueryContext(ctx, base+" WHERE w.project_id=?", projectID)
	default:
		rows, err = tx.QueryContext(ctx, base)
	}
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	resByEvent := make(map[string]time.Time)
	for rows.Next() {
		var reqID, evID, resolvedRaw string
		if err := rows.Scan(&reqID, &evID, &resolvedRaw); err != nil {
			return err
		}
		rt, err := parseRequiredRFC3339(resolvedRaw)
		if err != nil {
			return err
		}
		key := reqID + "\x00" + evID
		if prev, ok := resByEvent[key]; !ok || rt.Before(prev) {
			resByEvent[key] = rt
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for reqID, list := range events {
		for i := range list {
			if rt, ok := resByEvent[reqID+"\x00"+list[i].EventID]; ok {
				if list[i].ResolvedAt == nil || rt.Before(*list[i].ResolvedAt) {
					copied := rt
					list[i].ResolvedAt = &copied
				}
			}
		}
		events[reqID] = list
	}
	return nil
}
