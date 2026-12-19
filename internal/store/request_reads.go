package store

import (
	"context"
	"database/sql"
	"encoding/json"

	"github.com/lllypuk/artel/internal/domain"
)

type RequestQuery struct {
	ProjectID, Participant string
	After                  int64
	Limit                  int
}

// The CLI reads at most 4 MiB per response. Count encoded bytes, including
// JSON escaping, and reserve room for the page envelope and cursor.
const requestResponseBytes = 4 << 20

type RequestPage struct {
	Items     []json.RawMessage `json:"items"`
	NextAfter int64             `json:"next_after"`
}

func (s *Store) ReadRequest(ctx context.Context, target RequestTarget, q RequestQuery) (any, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	t := requestTx{ctx: ctx, tx: tx, RequestTarget: target}
	if err = t.authorize(); err != nil {
		return nil, err
	}
	switch t.Action {
	case "show":
		ws, found, err := loadRequestWorkspace(t.ctx, t.tx, t.RequestID)
		if err != nil {
			return nil, err
		}
		reviewRequired, err := t.resolvedReviewRequired()
		if err != nil {
			return nil, err
		}
		t.request.Workspace = domainRequestWorkspace(ws, found)
		t.request.ReviewRequired = reviewRequired
		return t.request, nil
	case "card":
		return t.card(t.CardID)
	case "review":
		return t.review(t.ReviewID)
	case "result":
		ws, found, err := loadRequestWorkspace(t.ctx, t.tx, t.RequestID)
		if err != nil {
			return nil, err
		}
		return domain.RequestOutcome{
			Workspace: domainRequestWorkspace(ws, found),
			Result:    t.request.Result,
		}, nil
	case "credential":
		return nil, t.participant(q.Participant)
	case "transitions":
		if _, err := t.card(t.CardID); err != nil {
			return nil, err
		}
	}
	return t.page(q)
}

func (t *requestTx) page(q RequestQuery) (RequestPage, error) {
	out := RequestPage{Items: []json.RawMessage{}}
	if q.Limit == 0 {
		q.Limit = 20
	}
	if q.After < 0 || q.Limit < 1 || q.Limit > 50 {
		return out, domain.Invalid("invalid request page")
	}
	if t.Action == "list" {
		return t.listRequestsPage(q)
	}
	var query string
	args := []any{t.RequestID}
	switch t.Action {
	case "cards":
		query = "SELECT rowid,record FROM request_cards WHERE request_id=? AND rowid>? ORDER BY rowid LIMIT ?"
		if t.Actor != domain.RequestOwner && t.Actor != domain.Coordinator {
			query = "SELECT rowid,record FROM request_cards WHERE request_id=? AND id=? AND rowid>? ORDER BY rowid LIMIT ?"
			args = append(args, t.Actor)
		}
	case "channel":
		query = "SELECT rowid,record FROM request_channel WHERE request_id=? AND rowid>? ORDER BY rowid LIMIT ?"
	case "decisions":
		query = "SELECT rowid,record FROM request_decisions WHERE request_id=? AND rowid>? ORDER BY rowid LIMIT ?"
	case "transitions":
		query = "SELECT rowid,record FROM request_transitions WHERE request_id=? AND card_id=? AND rowid>? ORDER BY rowid LIMIT ?"
		args = append(args, t.CardID)
	case "reviews":
		query = "SELECT rowid,record FROM request_reviews WHERE request_id=? AND rowid>? ORDER BY rowid LIMIT ?"
	default:
		return out, domain.Invalid("unknown request query")
	}
	rows, err := t.tx.QueryContext(t.ctx, query, append(args, q.After, q.Limit+1)...)
	if err != nil {
		return out, err
	}
	defer func() { _ = rows.Close() }()
	var cursor int64
	for rows.Next() {
		if len(out.Items) == q.Limit {
			out.NextAfter = cursor
			break
		}
		var data []byte
		if err := rows.Scan(&cursor, &data); err != nil {
			return out, err
		}
		out.Items = append(out.Items, data)
	}
	return out, rows.Err()
}

func (t *requestTx) listRequestsPage(q RequestQuery) (RequestPage, error) {
	out := RequestPage{Items: []json.RawMessage{}}
	if !observerUUID(q.ProjectID) {
		return out, domain.Invalid("project UUID required")
	}
	hasReviewReq, err := hasColumn(t.ctx, t.tx, "work_requests", "review_required")
	if err != nil {
		return out, err
	}
	hasProjMode, err := hasColumn(t.ctx, t.tx, "projects", "review_mode")
	if err != nil {
		return out, err
	}
	hasReviewCols := hasReviewReq && hasProjMode
	query := `SELECT r.rowid, r.record, w.base_revision, w.branch, w.worktree_path, w.state, 0, 'coordinator'
 FROM work_requests r
 LEFT JOIN request_workspaces w ON w.request_id=r.id
 WHERE r.project_id=? AND r.rowid>? ORDER BY r.rowid LIMIT ?`
	if hasReviewCols {
		query = `SELECT r.rowid, r.record, w.base_revision, w.branch, w.worktree_path, w.state, r.review_required, p.review_mode
 FROM work_requests r
 JOIN projects p ON p.id=r.project_id
 LEFT JOIN request_workspaces w ON w.request_id=r.id
 WHERE r.project_id=? AND r.rowid>? ORDER BY r.rowid LIMIT ?`
	}
	rows, err := t.tx.QueryContext(t.ctx, query, q.ProjectID, q.After, q.Limit+1)
	if err != nil {
		return out, err
	}
	defer func() { _ = rows.Close() }()
	var cursor int64
	remaining := requestResponseBytes - 64
	for rows.Next() {
		if len(out.Items) == q.Limit {
			out.NextAfter = cursor
			break
		}
		var rowID int64
		var data []byte
		var baseRev, branch, wtPath, wsState sql.NullString
		var reqRequired bool
		var projMode string
		if err := rows.Scan(&rowID, &data, &baseRev, &branch, &wtPath, &wsState, &reqRequired, &projMode); err != nil {
			return out, err
		}
		var req domain.Request
		if err := json.Unmarshal(data, &req); err != nil {
			return out, err
		}
		if hasReviewCols {
			if domain.IsRequestClosed(req.State) {
				req.ReviewRequired = reqRequired
			} else {
				req.ReviewRequired = reqRequired || projMode == string(domain.ReviewModeRevmux)
			}
		}
		if baseRev.Valid {
			req.Workspace = &domain.RequestWorkspace{
				BaseRevision: baseRev.String,
				Branch:       branch.String,
				Path:         wtPath.String,
				State:        wsState.String,
			}
		} else {
			req.Workspace = nil
		}
		encoded, err := json.Marshal(req)
		if err != nil {
			return out, err
		}
		if len(encoded)+1 > remaining {
			if len(out.Items) == 0 {
				return out, domain.Invalid("request exceeds page size")
			}
			out.NextAfter = cursor
			break
		}
		remaining -= len(encoded) + 1
		cursor = rowID
		out.Items = append(out.Items, encoded)
	}
	return out, rows.Err()
}
