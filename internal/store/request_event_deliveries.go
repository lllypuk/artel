package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/lllypuk/artel/internal/domain"
)

const eventDeliveryMethod = "ACP_EVENT_DELIVERY"

// RequestEventDeliveryQuery filters durable autonomous request events alongside
// one consumer's explicit external delivery confirmation state.
type RequestEventDeliveryQuery struct {
	Consumer   string
	InstanceID string
	RequestID  string
	ProjectID  string
	Kinds      []string
	State      string
	After      int64
	Limit      int
}

// RequestEventDeliveryPage returns a bounded chronological slice of events with
// explicit per-consumer confirmation status and advancing sequence cursor.
type RequestEventDeliveryPage struct {
	InstanceID string                        `json:"instance_id"`
	Consumer   string                        `json:"consumer"`
	Deliveries []domain.RequestEventDelivery `json:"deliveries"`
	NextAfter  int64                         `json:"next_after"`
	HasMore    bool                          `json:"has_more"`
}

// ConfirmEventDeliveryInput confirms that consumer externally delivered one
// durable request event (distinct from internal recording in arteld).
type ConfirmEventDeliveryInput struct {
	Consumer    string `json:"consumer"`
	InstanceID  string `json:"instance_id,omitempty"`
	DeliveryRef string `json:"delivery_ref,omitempty"`
}

func normalizeEventKinds(kinds []string) ([]string, error) {
	if len(kinds) == 0 {
		return nil, nil
	}
	if len(kinds) > 16 {
		return nil, domain.Invalid("too many event kind filters")
	}
	out := make([]string, 0, len(kinds))
	seen := make(map[string]struct{}, len(kinds))
	for _, raw := range kinds {
		k := strings.TrimSpace(raw)
		if !domain.ValidRequestEventKind(k) {
			return nil, domain.Invalid("invalid request event kind filter")
		}
		if _, dup := seen[k]; dup {
			return nil, domain.Invalid("duplicate request event kind filter")
		}
		seen[k] = struct{}{}
		out = append(out, k)
	}
	slices.Sort(out)
	return out, nil
}

func validateEventDeliveryQuery(q *RequestEventDeliveryQuery) error {
	if !domain.ValidEventConsumer(q.Consumer) {
		return domain.Invalid("canonical consumer identifier required")
	}
	if q.State == "" {
		q.State = domain.EventDeliveryStateAll
	}
	if !domain.ValidEventDeliveryState(q.State) {
		return domain.Invalid("invalid delivery state filter")
	}
	if q.Limit == 0 {
		q.Limit = 100
	}
	if q.After < 0 || q.Limit < 1 || q.Limit > 500 {
		return domain.Invalid("invalid event delivery cursor or limit")
	}
	if q.InstanceID != "" && !observerUUID(q.InstanceID) {
		return domain.Invalid("canonical instance UUID required")
	}
	if q.RequestID != "" && !observerUUID(q.RequestID) {
		return domain.Invalid("canonical request UUID required")
	}
	if q.ProjectID != "" && !observerUUID(q.ProjectID) {
		return domain.Invalid("canonical project UUID required")
	}
	kinds, err := normalizeEventKinds(q.Kinds)
	if err != nil {
		return err
	}
	q.Kinds = kinds
	return nil
}

func buildEventDeliverySelect(q RequestEventDeliveryQuery) (string, []any) {
	var b strings.Builder
	args := make([]any, 0, 6+len(q.Kinds))
	b.WriteString(`SELECT e.seq,e.event_id,e.request_id,e.project_id,e.kind,e.occurred_at,e.record,
 d.delivery_ref,d.confirmed_at
 FROM request_events e
 LEFT JOIN request_event_deliveries d ON d.consumer=? AND d.event_id=e.event_id
 WHERE e.seq>?`)
	args = append(args, q.Consumer, q.After)
	if q.RequestID != "" {
		b.WriteString(" AND e.request_id=?")
		args = append(args, q.RequestID)
	}
	if q.ProjectID != "" {
		b.WriteString(" AND e.project_id=?")
		args = append(args, q.ProjectID)
	}
	if len(q.Kinds) > 0 {
		inSQL, inArgs := sqlInClause(q.Kinds)
		b.WriteString(" AND e.kind IN " + inSQL)
		args = append(args, inArgs...)
	}
	switch q.State {
	case domain.EventDeliveryStateUnconfirmed:
		b.WriteString(" AND d.event_id IS NULL")
	case domain.EventDeliveryStateConfirmed:
		b.WriteString(" AND d.event_id IS NOT NULL")
	}
	b.WriteString(" ORDER BY e.seq ASC LIMIT ?")
	args = append(args, q.Limit+1)
	return b.String(), args
}

func decodeRequestEventFromRow(instanceID string, ev *domain.RequestEvent, rawRecord string) error {
	var payload requestEventPayload
	if err := json.Unmarshal([]byte(rawRecord), &payload); err != nil {
		return err
	}
	ev.InstanceID = instanceID
	ev.DecisionID = payload.DecisionID
	ev.CardID = payload.CardID
	ev.CardVersion = payload.CardVersion
	ev.CardVersions = payload.CardVersions
	ev.ResultVersion = payload.ResultVersion
	ev.DeliverableKind = payload.DeliverableKind
	ev.DeliveryTarget = payload.DeliveryTarget
	ev.PublicationState = payload.PublicationState
	ev.ArtifactID = payload.ArtifactID
	ev.ArtifactDigest = payload.ArtifactDigest
	ev.Revision = payload.Revision
	ev.BlockSource = payload.BlockSource
	ev.Participant = payload.Participant
	ev.ReviewID = payload.ReviewID
	ev.ReviewState = payload.ReviewState
	ev.ConsumedRounds = payload.ConsumedRounds
	ev.EffectiveMaxRounds = payload.EffectiveMaxRounds
	ev.CheckRunID = payload.CheckRunID
	ev.CheckState = payload.CheckState
	ev.ProposalVersion = payload.ProposalVersion
	ev.ReasonCode = payload.ReasonCode
	return nil
}

func buildEventDeliveryRecord(ev domain.RequestEvent, consumer string, deliveryRef, confirmedAt sql.NullString) domain.RequestEventDelivery {
	del := domain.RequestEventDelivery{
		RequestEvent:  ev,
		DeliveryKey:   domain.RequestEventDeliveryKey(ev.InstanceID, ev.EventID),
		Consumer:      consumer,
		DeliveryState: domain.EventDeliveryStateUnconfirmed,
	}
	if confirmedAt.Valid && confirmedAt.String != "" {
		ts := confirmedAt.String
		del.DeliveryState = domain.EventDeliveryStateConfirmed
		del.ConfirmedAt = &ts
		del.DeliveryRef = deliveryRef.String
		del.DeliveryLagMs = domain.ComputeEventDeliveryLagMs(ev.OccurredAt, del.ConfirmedAt)
	}
	return del
}

// ListRequestEventDeliveries returns durable autonomous request events paired
// with consumer's explicit external delivery confirmation status.
func (s *Store) ListRequestEventDeliveries(ctx context.Context, q RequestEventDeliveryQuery) (RequestEventDeliveryPage, error) {
	page := RequestEventDeliveryPage{Deliveries: []domain.RequestEventDelivery{}, NextAfter: q.After}
	if err := validateEventDeliveryQuery(&q); err != nil {
		return page, err
	}
	page.Consumer = q.Consumer
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return page, err
	}
	defer func() { _ = tx.Rollback() }()

	var high int64
	if err := tx.QueryRowContext(ctx, "SELECT instance_id,(SELECT coalesce(max(seq),0) FROM request_events) FROM metadata WHERE id=1").Scan(&page.InstanceID, &high); err != nil {
		return page, err
	}
	if (q.InstanceID != "" && q.InstanceID != page.InstanceID) || q.After > high {
		return page, &domain.Error{Code: "reset_required", Message: "event stream reset required"}
	}
	query, args := buildEventDeliverySelect(q)
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return page, err
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		if len(page.Deliveries) == q.Limit {
			page.HasMore = true
			break
		}
		var ev domain.RequestEvent
		var raw string
		var deliveryRef, confirmedAt sql.NullString
		if err := rows.Scan(&ev.Seq, &ev.EventID, &ev.RequestID, &ev.ProjectID, &ev.Kind, &ev.OccurredAt, &raw, &deliveryRef, &confirmedAt); err != nil {
			return page, err
		}
		if err := decodeRequestEventFromRow(page.InstanceID, &ev, raw); err != nil {
			return page, err
		}
		page.Deliveries = append(page.Deliveries, buildEventDeliveryRecord(ev, q.Consumer, deliveryRef, confirmedAt))
	}
	if err := rows.Err(); err != nil {
		return page, err
	}
	if err := rows.Close(); err != nil {
		return page, err
	}
	if page.HasMore {
		page.NextAfter = page.Deliveries[len(page.Deliveries)-1].Seq
	} else {
		page.NextAfter = max(q.After, high)
	}
	if err := tx.Commit(); err != nil && !errors.Is(err, sql.ErrTxDone) {
		return page, err
	}
	return page, nil
}

func validateConfirmEventDeliveryInput(eventID, key string, in ConfirmEventDeliveryInput) error {
	if !observerUUID(key) {
		return domain.Invalid("canonical idempotency UUID required")
	}
	if !observerUUID(eventID) {
		return domain.Invalid("canonical event_id UUID required")
	}
	if !domain.ValidEventConsumer(in.Consumer) {
		return domain.Invalid("canonical consumer identifier required")
	}
	if in.InstanceID != "" && !observerUUID(in.InstanceID) {
		return domain.Invalid("canonical instance_id UUID required")
	}
	if !domain.ValidCallbackClientRef(in.DeliveryRef) {
		return domain.Invalid("invalid delivery_ref")
	}
	return nil
}

// ConfirmRequestEventDelivery atomically records an initiator's external
// delivery confirmation for (instance_id, consumer, event_id), preserving
// idempotency across reconnects and duplicate confirmations.
func (s *Store) ConfirmRequestEventDelivery(ctx context.Context, eventID, key string, in ConfirmEventDeliveryInput) (Result, error) {
	if err := validateConfirmEventDeliveryInput(eventID, key, in); err != nil {
		return Result{}, err
	}
	m := Mutation{
		Key:    key,
		Method: eventDeliveryMethod,
		Path:   "/acp/v1/events/" + eventID + "/confirm-delivery",
		Hash:   observerHash(in),
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = tx.Rollback() }()

	if replay, ok, err := lookupMutationReceiptTx(ctx, tx, m); err != nil || ok {
		return replay, err
	}
	var instanceID string
	if err := tx.QueryRowContext(ctx, "SELECT instance_id FROM metadata WHERE id=1").Scan(&instanceID); err != nil {
		return Result{}, err
	}
	if in.InstanceID != "" && in.InstanceID != instanceID {
		return Result{}, &domain.Error{Code: "reset_required", Message: "event stream reset required"}
	}
	var ev domain.RequestEvent
	var raw string
	err = tx.QueryRowContext(ctx,
		`SELECT seq,event_id,request_id,project_id,kind,occurred_at,record FROM request_events WHERE event_id=?`,
		eventID).Scan(&ev.Seq, &ev.EventID, &ev.RequestID, &ev.ProjectID, &ev.Kind, &ev.OccurredAt, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return Result{}, &domain.Error{Code: "not_found", Message: "request event not found"}
	}
	if err != nil {
		return Result{}, err
	}
	if err := decodeRequestEventFromRow(instanceID, &ev, raw); err != nil {
		return Result{}, err
	}

	var existingRef, existingConfirmedAt string
	err = tx.QueryRowContext(ctx,
		`SELECT delivery_ref, confirmed_at FROM request_event_deliveries WHERE consumer=? AND event_id=?`,
		in.Consumer, eventID).Scan(&existingRef, &existingConfirmedAt)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return Result{}, err
	}
	alreadyConfirmed := err == nil
	confirmedAt := existingConfirmedAt
	deliveryRef := existingRef
	if alreadyConfirmed {
		if in.DeliveryRef != "" && in.DeliveryRef != existingRef {
			return Result{}, domain.Conflict("event delivery already confirmed with a different delivery_ref")
		}
	} else {
		confirmedAt = time.Now().UTC().Format(time.RFC3339Nano)
		deliveryRef = in.DeliveryRef
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO request_event_deliveries(consumer,event_id,event_seq,request_id,project_id,kind,delivery_ref,confirmed_at)
 VALUES(?,?,?,?,?,?,?,?)`,
			in.Consumer, ev.EventID, ev.Seq, ev.RequestID, ev.ProjectID, ev.Kind, deliveryRef, confirmedAt); err != nil {
			return Result{}, err
		}
	}
	conf := domain.EventDeliveryConfirmation{
		Delivery: buildEventDeliveryRecord(ev, in.Consumer,
			sql.NullString{String: deliveryRef, Valid: deliveryRef != ""},
			sql.NullString{String: confirmedAt, Valid: true}),
		AlreadyConfirmed: alreadyConfirmed,
	}
	body, err := json.Marshal(conf)
	if err != nil {
		return Result{}, err
	}
	res := Result{Status: http.StatusOK, Body: body}
	if err := resultReceipt(ctx, tx, m, res); err != nil {
		return Result{}, err
	}
	return res, tx.Commit()
}
