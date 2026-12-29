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

// collectActiveDeliveryRequestIDsTx gathers request IDs participating in any
// unfinished merge train item or unfinished delivery group using uncorrelated
// queries so closed=recent avoids per-row correlated table scans (#634).
func collectActiveDeliveryRequestIDsTx(ctx context.Context, tx *sql.Tx) ([]string, error) {
	seen := make(map[string]bool)
	addRows := func(query string) error {
		rows, err := tx.QueryContext(ctx, query)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return err
			}
			if id != "" {
				seen[id] = true
			}
		}
		return rows.Err()
	}

	if hasMT, err := hasTable(ctx, tx, "merge_train_items"); err != nil {
		return nil, err
	} else if hasMT {
		q := `SELECT current_request_id FROM merge_train_items WHERE state NOT IN ('merged','cancelled')
			UNION SELECT initial_request_id FROM merge_train_items WHERE state NOT IN ('merged','cancelled')`
		if hasMTR, err := hasTable(ctx, tx, "merge_train_revisions"); err != nil {
			return nil, err
		} else if hasMTR {
			q += ` UNION SELECT mtr.request_id FROM merge_train_items mt JOIN merge_train_revisions mtr ON mtr.item_id=mt.id WHERE mt.state NOT IN ('merged','cancelled')`
		}
		if err := addRows(q); err != nil {
			return nil, err
		}
		if err := addActiveMergeTrainContributorsTx(ctx, tx, seen); err != nil {
			return nil, err
		}
	}

	if hasDG, err := hasTable(ctx, tx, "delivery_groups"); err != nil {
		return nil, err
	} else if hasDG {
		const activeGroupsCTE = `WITH active_groups(id) AS (
			SELECT dg.id FROM delivery_groups dg
			WHERE dg.decision_state = 'awaiting_decision'
			   OR NOT EXISTS (SELECT 1 FROM delivery_units du WHERE du.group_id = dg.id)
			   OR EXISTS (SELECT 1 FROM delivery_unit_deliveries dud WHERE dud.group_id = dg.id AND dud.state IN ('in_progress','unknown'))
			   OR EXISTS (
				SELECT 1 FROM delivery_units du
				WHERE du.group_id = dg.id
				  AND NOT EXISTS (
					SELECT 1 FROM delivery_unit_deliveries dud
					WHERE dud.unit_id = du.id AND dud.state = 'succeeded'
				  )
			   )
		)
		SELECT dgm.request_id FROM delivery_group_members dgm JOIN active_groups ag ON ag.id = dgm.group_id
		UNION
		SELECT dum.request_id FROM delivery_unit_members dum JOIN active_groups ag ON ag.id = dum.group_id`
		if err := addRows(activeGroupsCTE); err != nil {
			return nil, err
		}
	}

	if len(seen) == 0 {
		return nil, nil
	}
	out := make([]string, 0, len(seen))
	for id := range seen {
		out = append(out, id)
	}
	return out, nil
}

func addActiveMergeTrainContributorsTx(ctx context.Context, tx *sql.Tx, seen map[string]bool) error {
	mtRows, err := tx.QueryContext(ctx, `SELECT id, current_request_id FROM merge_train_items WHERE state NOT IN ('merged','cancelled')`)
	if err != nil {
		return err
	}
	type activeMT struct{ id, cur string }
	var activeItems []activeMT
	for mtRows.Next() {
		var it activeMT
		if err := mtRows.Scan(&it.id, &it.cur); err != nil {
			_ = mtRows.Close()
			return err
		}
		activeItems = append(activeItems, it)
	}
	if err := mtRows.Err(); err != nil {
		_ = mtRows.Close()
		return err
	}
	_ = mtRows.Close()
	for _, it := range activeItems {
		_, _, contrib, err := resolveMergeTrainContinuationRangeTx(ctx, tx, it.id, it.cur)
		if err != nil {
			return err
		}
		for _, cid := range contrib {
			if cid != "" {
				seen[cid] = true
			}
		}
	}
	return nil
}

// recentClosedRequestPredicateTx builds the shared SQL visibility predicate for
// closed=recent on terminal work_requests (strictly before LIMIT+1, without
// joins that duplicate rows; uses an uncorrelated IN(...) list up to
// kanbanInChunkSize=500 active delivery requests and falls back to EXISTS above
// that threshold to stay below SQLite's bind-parameter limit).
func recentClosedRequestPredicateTx(ctx context.Context, tx *sql.Tx, asOf time.Time) (string, []any, error) {
	hasClosedAt, err := hasColumn(ctx, tx, "work_requests", "closed_at")
	if err != nil || !hasClosedAt {
		return "", nil, err
	}
	cutoff := asOf.UTC().Add(-RecentClosedWindow).Format(closedAtUTCFormat)
	activeIDs, err := collectActiveDeliveryRequestIDsTx(ctx, tx)
	if err != nil {
		return "", nil, err
	}
	if len(activeIDs) == 0 {
		return `(r.closed_at = '' OR r.closed_at > ?)`, []any{cutoff}, nil
	}
	if len(activeIDs) <= kanbanInChunkSize {
		inSQL, idArgs := sqlInClause(activeIDs)
		args := make([]any, 0, 1+len(idArgs))
		args = append(args, cutoff)
		args = append(args, idArgs...)
		return `(r.closed_at = '' OR r.closed_at > ? OR (coalesce(json_extract(r.record,'$.state'),'') = 'done' AND r.id IN ` + inSQL + `))`, args, nil
	}
	// Fallback for >500 simultaneously active delivery requests to stay under SQLite parameter caps.
	return `(r.closed_at = '' OR r.closed_at > ? OR (coalesce(json_extract(r.record,'$.state'),'') = 'done' AND (
		EXISTS (SELECT 1 FROM merge_train_items mt WHERE mt.state NOT IN ('merged','cancelled') AND (mt.current_request_id=r.id OR mt.initial_request_id=r.id OR EXISTS (SELECT 1 FROM merge_train_revisions mtr WHERE mtr.item_id=mt.id AND mtr.request_id=r.id)))
		OR EXISTS (SELECT 1 FROM delivery_groups dg WHERE (EXISTS (SELECT 1 FROM delivery_group_members dgm WHERE dgm.group_id=dg.id AND dgm.request_id=r.id) OR EXISTS (SELECT 1 FROM delivery_unit_members dum WHERE dum.group_id=dg.id AND dum.request_id=r.id)) AND (dg.decision_state='awaiting_decision' OR NOT EXISTS (SELECT 1 FROM delivery_units du WHERE du.group_id=dg.id) OR EXISTS (SELECT 1 FROM delivery_unit_deliveries dud WHERE dud.group_id=dg.id AND dud.state IN ('in_progress','unknown')) OR EXISTS (SELECT 1 FROM delivery_units du WHERE du.group_id=dg.id AND NOT EXISTS (SELECT 1 FROM delivery_unit_deliveries dud WHERE dud.unit_id=du.id AND dud.state='succeeded'))))
	)))`, []any{cutoff}, nil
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

// LookupRequestByNumber resolves a stable positive request short_id to its
// canonical UUID, project ID, and current state.
func (s *Store) LookupRequestByNumber(ctx context.Context, shortID int64) (domain.RequestNumberLookup, error) {
	if shortID <= 0 {
		return domain.RequestNumberLookup{}, domain.Invalid("short_id must be a positive integer")
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return domain.RequestNumberLookup{}, err
	}
	defer func() { _ = tx.Rollback() }()
	var out domain.RequestNumberLookup
	err = tx.QueryRowContext(ctx, `SELECT rn.short_id, r.id, r.project_id, coalesce(json_extract(r.record,'$.state'),'')
 FROM request_numbers rn
 JOIN work_requests r ON r.id=rn.request_id
 WHERE rn.short_id=?`, shortID).Scan(&out.ShortID, &out.RequestID, &out.ProjectID, &out.State)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.RequestNumberLookup{}, &domain.Error{Code: "not_found", Message: "request not found"}
	}
	if err != nil {
		return domain.RequestNumberLookup{}, err
	}
	return out, tx.Commit()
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
