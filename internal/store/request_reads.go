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
		return t.request, nil
	case "card":
		return t.card(t.CardID)
	case "result":
		return struct {
			Result *domain.RequestResult `json:"result"`
		}{t.request.Result}, nil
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
	var query string
	args := []any{t.RequestID}
	switch t.Action {
	case "list":
		if !observerUUID(q.ProjectID) {
			return out, domain.Invalid("project UUID required")
		}
		query = "SELECT rowid,record FROM work_requests WHERE project_id=? AND rowid>? ORDER BY rowid LIMIT ?"
		args = []any{q.ProjectID}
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
