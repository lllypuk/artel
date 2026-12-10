package store

import (
	"context"
	"database/sql"
	_ "embed"
	"time"

	"github.com/google/uuid"
	"github.com/lllypuk/artel/internal/domain"
)

//go:embed acp_review_migration.sql
var v8Reviews string

func reconcileV8Reviews(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx, v8Reviews)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	type repair struct {
		request string
		wake    bool
	}
	var repairs []repair
	for rows.Next() {
		var r repair
		if err := rows.Scan(&r.request, &r.wake); err != nil {
			return err
		}
		repairs = append(repairs, r)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	t := requestTx{ctx: ctx, tx: tx}
	for _, r := range repairs {
		if r.wake {
			_, err = tx.ExecContext(ctx, "UPDATE acp_assignments SET wake=wake+1 WHERE request_id=? AND participant='coordinator'", r.request)
		} else {
			note := domain.ChannelMessage{ID: uuid.NewString(), RequestID: r.request, Author: "arteld", Recipient: domain.RequestOwner,
				Text:      "ACP upgrade found a card awaiting review. Its handoff could not be established. Inspect the cards and channel, then message the coordinator with the verified next action.",
				CreatedAt: time.Now().UTC().Format(time.RFC3339Nano)}
			err = t.write("INSERT INTO request_channel(record,id,request_id) VALUES(?,?,?)", note, note.ID, r.request)
		}
		if err != nil {
			return err
		}
	}
	return nil
}
