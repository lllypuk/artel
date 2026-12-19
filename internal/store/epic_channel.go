package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

const (
	epicChannelActionPublish = "epic-channel-publish"
	epicChannelActionRead    = "epic-channel-read"
	epicChannelActionAck     = "epic-channel-ack"
)

// PublishEpicChannelInput is the caller-supplied payload for publishing a short
// decision to the caller request's (project_id, epic_key) channel. All source
// and identity metadata are derived server-side from the active assignment.
type PublishEpicChannelInput struct {
	Text string `json:"text"`
}

// AckEpicChannelInput explicitly advances the caller participant's durable read
// cursor up to an existing message sequence in its own epic channel.
type AckEpicChannelInput struct {
	ThroughSeq int64 `json:"through_seq"`
}

// EpicChannelQuery controls read-only pagination over an epic channel.
type EpicChannelQuery struct {
	Mode  string
	After int64
	Limit int
}

func migrateEpicChannel(ctx context.Context, tx *sql.Tx, version int) error {
	if version < 26 {
		if _, err := tx.ExecContext(ctx, epicChannelSchema); err != nil {
			return fmt.Errorf("upgrade epic channel schema: %w", err)
		}
	}
	return requireSchemaQueries(ctx, tx, []string{
		"SELECT project_id,epic_key,seq,id,source_request_id,author,author_role,created_at,record FROM epic_channel_messages LIMIT 0",
		"SELECT request_id,participant,project_id,epic_key,last_read_seq,updated_at FROM epic_channel_reads LIMIT 0",
	}, "invalid epic channel schema")
}

func normalizeEpicChannelTarget(action string, target RequestTarget) RequestTarget {
	return RequestTarget{
		Action:    action,
		Actor:     target.Actor,
		RequestID: target.RequestID,
		Claim:     target.Claim,
	}
}

func epicChannelMutation(target RequestTarget, key string, input any) Mutation {
	return Mutation{
		Key:    key,
		Method: "ACP",
		Path:   target.Action,
		Hash: observerHash(struct {
			Target RequestTarget
			Input  any
		}{target, input}),
	}
}

func (t *requestTx) authorizeEpicChannel() error {
	if t.Actor == domain.RequestOwner {
		return requestDenied()
	}
	if t.Claim == "" {
		return &domain.Error{Code: "unauthorized", Message: "valid request credential required"}
	}
	if err := t.authorizeClaim(); err != nil {
		return err
	}
	if err := t.participant(t.Actor); err != nil {
		return err
	}
	var err error
	t.request, err = requestRecord[domain.Request](t.tx.QueryRowContext(t.ctx, "SELECT record FROM work_requests WHERE id=?", t.RequestID))
	if err != nil {
		return err
	}
	if t.request.EpicKey == "" {
		return &domain.Error{Code: "forbidden", Message: "request is not bound to an epic"}
	}
	return nil
}

// PublishEpicChannelMessage appends one immutable short decision to the
// (project_id, epic_key) channel of target.RequestID. It verifies an active
// running claim before checking idempotency receipts, never touches
// request_channel or acp_assignments, and never advances read cursors.
func (s *Store) PublishEpicChannelMessage(ctx context.Context, target RequestTarget, key string, in PublishEpicChannelInput) (Result, error) {
	if !observerUUID(key) {
		return Result{}, domain.Invalid("canonical idempotency UUID required")
	}
	target = normalizeEpicChannelTarget(epicChannelActionPublish, target)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = tx.Rollback() }()
	t := requestTx{ctx: ctx, tx: tx, RequestTarget: target, now: time.Now().UTC().Format(time.RFC3339Nano)}
	if err := t.authorizeEpicChannel(); err != nil {
		return Result{}, err
	}
	if err := checkClaimEpicGoalBindingTx(ctx, tx, t.RequestID, t.Actor, t.Claim); err != nil {
		return Result{}, err
	}
	m := epicChannelMutation(t.RequestTarget, key, in)
	if res, found, err := resultReplay(ctx, tx, m, false); err != nil || found {
		return res, err
	}
	if err := t.writableProject(t.request.ProjectID); err != nil {
		return Result{}, err
	}
	if domain.IsRequestClosed(t.request.State) {
		return Result{}, domain.Conflict("request is closed")
	}
	if !validResultText(in.Text, domain.EpicChannelMaxTextBytes, true) {
		return Result{}, domain.Invalid("epic channel text required")
	}
	var nextSeq int64
	if err := tx.QueryRowContext(ctx,
		"SELECT COALESCE(MAX(seq), 0) + 1 FROM epic_channel_messages WHERE project_id=? AND epic_key=?",
		t.request.ProjectID, t.request.EpicKey).Scan(&nextSeq); err != nil {
		return Result{}, err
	}
	msg := domain.EpicChannelMessage{
		ID:              uuid.NewV4().String(),
		Seq:             nextSeq,
		ProjectID:       t.request.ProjectID,
		EpicKey:         t.request.EpicKey,
		SourceRequestID: t.RequestID,
		Author:          t.Actor,
		AuthorRole:      domain.EpicChannelAuthorRole(t.Actor),
		Text:            in.Text,
		CreatedAt:       t.now,
	}
	body, err := json.Marshal(msg)
	if err != nil {
		return Result{}, err
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO epic_channel_messages(project_id,epic_key,seq,id,source_request_id,author,author_role,created_at,record)
 VALUES(?,?,?,?,?,?,?,?,?)`,
		msg.ProjectID, msg.EpicKey, msg.Seq, msg.ID, msg.SourceRequestID, msg.Author, msg.AuthorRole, msg.CreatedAt, string(body)); err != nil {
		return Result{}, err
	}
	result := Result{Status: 200, Body: body}
	if err := resultReceipt(ctx, tx, m, result); err != nil {
		return Result{}, err
	}
	return result, tx.Commit()
}

// ReadEpicChannel returns either unread messages (after the participant's
// stored cursor) or full history (ignoring the stored cursor) without mutating
// any read position.
func (s *Store) ReadEpicChannel(ctx context.Context, target RequestTarget, q EpicChannelQuery) (domain.EpicChannelPage, error) {
	target = normalizeEpicChannelTarget(epicChannelActionRead, target)
	if q.Mode == "" {
		q.Mode = domain.EpicChannelModeUnread
	}
	if q.Mode != domain.EpicChannelModeUnread && q.Mode != domain.EpicChannelModeHistory {
		return domain.EpicChannelPage{}, domain.Invalid("invalid epic channel mode")
	}
	if q.Limit == 0 {
		q.Limit = 20
	}
	if q.After < 0 || q.Limit < 1 || q.Limit > 50 {
		return domain.EpicChannelPage{}, domain.Invalid("invalid request page")
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return domain.EpicChannelPage{}, err
	}
	defer func() { _ = tx.Rollback() }()
	t := requestTx{ctx: ctx, tx: tx, RequestTarget: target}
	if err := t.authorizeEpicChannel(); err != nil {
		return domain.EpicChannelPage{}, err
	}
	var readSeq int64
	err = tx.QueryRowContext(ctx,
		"SELECT last_read_seq FROM epic_channel_reads WHERE request_id=? AND participant=?",
		t.RequestID, t.Actor).Scan(&readSeq)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return domain.EpicChannelPage{}, err
	}
	afterSeq := q.After
	if q.Mode == domain.EpicChannelModeUnread && readSeq > afterSeq {
		afterSeq = readSeq
	}
	rows, err := tx.QueryContext(ctx,
		`SELECT seq, record FROM epic_channel_messages
 WHERE project_id=? AND epic_key=? AND seq>?
 ORDER BY seq LIMIT ?`,
		t.request.ProjectID, t.request.EpicKey, afterSeq, q.Limit+1)
	if err != nil {
		return domain.EpicChannelPage{}, err
	}
	defer func() { _ = rows.Close() }()
	page := domain.EpicChannelPage{
		ProjectID: t.request.ProjectID,
		EpicKey:   t.request.EpicKey,
		Mode:      q.Mode,
		ReadSeq:   readSeq,
		Items:     []domain.EpicChannelMessage{},
	}
	var cursor int64
	for rows.Next() {
		if len(page.Items) == q.Limit {
			page.NextAfter = cursor
			break
		}
		var data []byte
		if err := rows.Scan(&cursor, &data); err != nil {
			return domain.EpicChannelPage{}, err
		}
		var msg domain.EpicChannelMessage
		if err := json.Unmarshal(data, &msg); err != nil {
			return domain.EpicChannelPage{}, err
		}
		page.Items = append(page.Items, msg)
	}
	return page, rows.Err()
}

// AckEpicChannel monotonically advances the logical participant's durable read
// cursor up to in.ThroughSeq, requiring that in.ThroughSeq already exists in
// this request's (project_id, epic_key) channel.
func (s *Store) AckEpicChannel(ctx context.Context, target RequestTarget, key string, in AckEpicChannelInput) (Result, error) {
	if !observerUUID(key) {
		return Result{}, domain.Invalid("canonical idempotency UUID required")
	}
	target = normalizeEpicChannelTarget(epicChannelActionAck, target)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = tx.Rollback() }()
	t := requestTx{ctx: ctx, tx: tx, RequestTarget: target, now: time.Now().UTC().Format(time.RFC3339Nano)}
	if err := t.authorizeEpicChannel(); err != nil {
		return Result{}, err
	}
	if err := checkClaimEpicGoalBindingTx(ctx, tx, t.RequestID, t.Actor, t.Claim); err != nil {
		return Result{}, err
	}
	m := epicChannelMutation(t.RequestTarget, key, in)
	if res, found, err := resultReplay(ctx, tx, m, false); err != nil || found {
		return res, err
	}
	if err := t.writableProject(t.request.ProjectID); err != nil {
		return Result{}, err
	}
	if domain.IsRequestClosed(t.request.State) {
		return Result{}, domain.Conflict("request is closed")
	}
	if in.ThroughSeq < 1 {
		return Result{}, domain.Invalid("positive through_seq required")
	}
	var exists bool
	if err := tx.QueryRowContext(ctx,
		"SELECT EXISTS(SELECT 1 FROM epic_channel_messages WHERE project_id=? AND epic_key=? AND seq=?)",
		t.request.ProjectID, t.request.EpicKey, in.ThroughSeq).Scan(&exists); err != nil {
		return Result{}, err
	}
	if !exists {
		return Result{}, domain.Conflict("epic channel sequence not found")
	}
	cursor := domain.EpicChannelCursor{
		RequestID:   t.RequestID,
		Participant: t.Actor,
		ProjectID:   t.request.ProjectID,
		EpicKey:     t.request.EpicKey,
		LastReadSeq: in.ThroughSeq,
		UpdatedAt:   t.now,
	}
	var existingSeq int64
	var existingUpdatedAt string
	err = tx.QueryRowContext(ctx,
		"SELECT last_read_seq, updated_at FROM epic_channel_reads WHERE request_id=? AND participant=?",
		t.RequestID, t.Actor).Scan(&existingSeq, &existingUpdatedAt)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO epic_channel_reads(request_id,participant,project_id,epic_key,last_read_seq,updated_at)
 VALUES(?,?,?,?,?,?)`,
			cursor.RequestID, cursor.Participant, cursor.ProjectID, cursor.EpicKey, cursor.LastReadSeq, cursor.UpdatedAt); err != nil {
			return Result{}, err
		}
	case err != nil:
		return Result{}, err
	case in.ThroughSeq > existingSeq:
		if _, err := tx.ExecContext(ctx,
			"UPDATE epic_channel_reads SET last_read_seq=?, updated_at=? WHERE request_id=? AND participant=?",
			cursor.LastReadSeq, cursor.UpdatedAt, cursor.RequestID, cursor.Participant); err != nil {
			return Result{}, err
		}
	default:
		cursor.LastReadSeq = existingSeq
		cursor.UpdatedAt = existingUpdatedAt
	}
	body, err := json.Marshal(cursor)
	if err != nil {
		return Result{}, err
	}
	result := Result{Status: 200, Body: body}
	if err := resultReceipt(ctx, tx, m, result); err != nil {
		return Result{}, err
	}
	return result, tx.Commit()
}
