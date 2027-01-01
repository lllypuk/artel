package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

// RequestEventQuery filters durable autonomous request events from a stored cursor.
type RequestEventQuery struct {
	InstanceID string
	RequestID  string
	ProjectID  string
	After      int64
	Limit      int
}

// RequestEventPage is one bounded, chronologically ordered slice of durable
// autonomous request events alongside the advancing cursor and instance identity.
type RequestEventPage struct {
	InstanceID string                `json:"instance_id"`
	Events     []domain.RequestEvent `json:"events"`
	NextAfter  int64                 `json:"next_after"`
	HasMore    bool                  `json:"has_more"`
}

type requestEventPayload struct {
	DecisionID         string   `json:"decision_id,omitempty"`
	CardID             string   `json:"card_id,omitempty"`
	CardVersion        int64    `json:"card_version,omitempty"`
	CardVersions       []string `json:"card_versions,omitempty"`
	ResultVersion      int64    `json:"result_version,omitempty"`
	DeliverableKind    string   `json:"deliverable_kind,omitempty"`
	DeliveryTarget     string   `json:"delivery_target,omitempty"`
	PublicationState   string   `json:"publication_state,omitempty"`
	ArtifactID         string   `json:"artifact_id,omitempty"`
	ArtifactDigest     string   `json:"artifact_digest,omitempty"`
	Revision           string   `json:"revision,omitempty"`
	BlockSource        string   `json:"block_source,omitempty"`
	Participant        string   `json:"participant,omitempty"`
	ReviewID           string   `json:"review_id,omitempty"`
	ReviewState        string   `json:"review_state,omitempty"`
	ConsumedRounds     int      `json:"consumed_rounds,omitempty"`
	EffectiveMaxRounds int      `json:"effective_max_rounds,omitempty"`
	CheckRunID         string   `json:"check_run_id,omitempty"`
	CheckState         string   `json:"check_state,omitempty"`
	ProposalVersion    int64    `json:"proposal_version,omitempty"`
	ReasonCode         string   `json:"reason_code,omitempty"`
}

func migrateRequestEvents(ctx context.Context, tx *sql.Tx, version int) error {
	if version < 14 {
		if _, err := tx.ExecContext(ctx, requestEventsSchema); err != nil {
			return fmt.Errorf("upgrade request events schema: %w", err)
		}
	}
	return requireSchemaQueries(ctx, tx, []string{
		"SELECT seq,event_id,request_id,project_id,kind,occurred_at,record FROM request_events LIMIT 0",
	}, "invalid request events schema")
}

func sanitizeRequestEventPayload(ev domain.RequestEvent) (requestEventPayload, error) {
	if !domain.ValidRequestEventKind(ev.Kind) {
		return requestEventPayload{}, domain.Invalid("unsupported request event kind")
	}
	switch ev.Kind {
	case domain.RequestEventDecisionRequested, domain.RequestEventDecisionAnswered:
		return requestEventPayload{DecisionID: ev.DecisionID}, nil
	case domain.RequestEventCardDone:
		return requestEventPayload{
			CardID:         ev.CardID,
			CardVersion:    ev.CardVersion,
			Revision:       ev.Revision,
			ArtifactID:     ev.ArtifactID,
			ArtifactDigest: ev.ArtifactDigest,
		}, nil
	case domain.RequestEventCardResultAccepted:
		return requestEventPayload{
			CardID:           ev.CardID,
			CardVersion:      ev.CardVersion,
			ResultVersion:    ev.ResultVersion,
			DeliverableKind:  ev.DeliverableKind,
			DeliveryTarget:   ev.DeliveryTarget,
			PublicationState: ev.PublicationState,
			Revision:         ev.Revision,
			ArtifactID:       ev.ArtifactID,
			ArtifactDigest:   ev.ArtifactDigest,
		}, nil
	case domain.RequestEventCardDeliveryUpdated:
		if !observerUUID(ev.CardID) || ev.ResultVersion < 1 || !domain.ValidCardPublicationState(ev.PublicationState) {
			return requestEventPayload{}, domain.Invalid("invalid card_delivery_updated event metadata")
		}
		if ev.Revision != "" && !validRevision(ev.Revision) {
			return requestEventPayload{}, domain.Invalid("invalid card_delivery_updated revision")
		}
		return requestEventPayload{
			CardID:           ev.CardID,
			ResultVersion:    ev.ResultVersion,
			PublicationState: ev.PublicationState,
			Revision:         ev.Revision,
		}, nil
	case domain.RequestEventRequestCompleted:
		return requestEventPayload{Revision: ev.Revision}, nil
	case domain.RequestEventClosedExternal:
		return requestEventPayload{}, nil
	case domain.RequestEventPlanProposalReady,
		domain.RequestEventPlanApproved,
		domain.RequestEventPlanRevisionRequested,
		domain.RequestEventPlanRejected,
		domain.RequestEventPlanResearchBlocked:
		return sanitizePlanEventPayload(ev)
	case domain.RequestEventWorkBlocked:
		return sanitizeWorkBlockedEventPayload(ev)
	case domain.RequestEventReviewCandidateReady:
		return sanitizeReviewCandidateReadyEventPayload(ev)
	default:
		return requestEventPayload{}, domain.Invalid("unsupported request event kind")
	}
}

func sanitizeReviewCandidateReadyEventPayload(ev domain.RequestEvent) (requestEventPayload, error) {
	if !validRevision(ev.Revision) || len(ev.CardVersions) == 0 || !observerUUID(ev.ReviewID) ||
		ev.ConsumedRounds < 1 || ev.EffectiveMaxRounds < 1 {
		return requestEventPayload{}, domain.Invalid("invalid review_candidate_ready event metadata")
	}
	if ev.CardID != "" && !observerUUID(ev.CardID) {
		return requestEventPayload{}, domain.Invalid("invalid review_candidate_ready card_id")
	}
	if ev.ResultVersion < 0 || (ev.ResultVersion > 0 && ev.CardID == "") {
		return requestEventPayload{}, domain.Invalid("invalid review_candidate_ready result_version")
	}
	cardVersions := make([]string, len(ev.CardVersions))
	copy(cardVersions, ev.CardVersions)
	return requestEventPayload{
		CardID:             ev.CardID,
		ResultVersion:      ev.ResultVersion,
		Revision:           ev.Revision,
		CardVersions:       cardVersions,
		ReviewID:           ev.ReviewID,
		ConsumedRounds:     ev.ConsumedRounds,
		EffectiveMaxRounds: ev.EffectiveMaxRounds,
	}, nil
}

func sanitizeWorkBlockedEventPayload(ev domain.RequestEvent) (requestEventPayload, error) {
	if ev.CardID != "" && !observerUUID(ev.CardID) {
		return requestEventPayload{}, domain.Invalid("invalid card_id for work_blocked")
	}
	if ev.ResultVersion < 0 || (ev.ResultVersion > 0 && ev.CardID == "") {
		return requestEventPayload{}, domain.Invalid("invalid result_version for work_blocked")
	}
	switch ev.BlockSource {
	case domain.RequestBlockSourceACP:
		if ev.ReasonCode != "" && ev.ReasonCode != domain.RequestBlockReasonReviewRoundLimit {
			return requestEventPayload{}, domain.Invalid("invalid reason_code for acp work_blocked")
		}
		return requestEventPayload{
			BlockSource:   domain.RequestBlockSourceACP,
			Participant:   ev.Participant,
			CardID:        ev.CardID,
			ResultVersion: ev.ResultVersion,
			ReasonCode:    ev.ReasonCode,
		}, nil
	case domain.RequestBlockSourceReview:
		if !domain.ValidRequestBlockReviewState(ev.ReviewState) {
			return requestEventPayload{}, domain.Invalid("invalid review_state for work_blocked")
		}
		participant := ""
		if ev.Participant == domain.Coordinator || observerUUID(ev.Participant) {
			participant = ev.Participant
		}
		return requestEventPayload{
			BlockSource:   domain.RequestBlockSourceReview,
			Participant:   participant,
			CardID:        ev.CardID,
			ResultVersion: ev.ResultVersion,
			ReviewID:      ev.ReviewID,
			ReviewState:   ev.ReviewState,
		}, nil
	case domain.RequestBlockSourceAcceptanceCheck:
		if !domain.ValidRequestBlockCheckState(ev.CheckState) {
			return requestEventPayload{}, domain.Invalid("invalid check_state for work_blocked")
		}
		participant := ""
		if ev.Participant == domain.Coordinator || observerUUID(ev.Participant) {
			participant = ev.Participant
		}
		return requestEventPayload{
			BlockSource:   domain.RequestBlockSourceAcceptanceCheck,
			Participant:   participant,
			CardID:        ev.CardID,
			ResultVersion: ev.ResultVersion,
			CheckRunID:    ev.CheckRunID,
			CheckState:    ev.CheckState,
		}, nil
	default:
		return requestEventPayload{}, domain.Invalid("invalid block_source for work_blocked")
	}
}

func sanitizePlanEventPayload(ev domain.RequestEvent) (requestEventPayload, error) {
	if ev.Kind == domain.RequestEventPlanResearchBlocked {
		if ev.ReasonCode == "" {
			return requestEventPayload{}, domain.Invalid("nonempty reason_code required")
		}
		return requestEventPayload{ReasonCode: ev.ReasonCode}, nil
	}
	minVer := int64(1)
	if ev.Kind == domain.RequestEventPlanRejected {
		minVer = 0
	}
	if ev.ProposalVersion < minVer {
		return requestEventPayload{}, domain.Invalid("valid proposal_version required")
	}
	return requestEventPayload{ProposalVersion: ev.ProposalVersion}, nil
}

func insertRequestEventTx(ctx context.Context, tx *sql.Tx, ev domain.RequestEvent) error {
	exists, err := hasTable(ctx, tx, "request_events")
	if err != nil || !exists {
		return err
	}
	if ev.ProjectID == "" {
		if err := tx.QueryRowContext(ctx, "SELECT project_id FROM work_requests WHERE id=?", ev.RequestID).Scan(&ev.ProjectID); err != nil {
			return err
		}
	}
	if ev.EventID == "" {
		ev.EventID = uuid.NewV4().String()
	}
	payload, err := sanitizeRequestEventPayload(ev)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx,
		`INSERT INTO request_events(event_id,request_id,project_id,kind,occurred_at,record) VALUES(?,?,?,?,?,?)`,
		ev.EventID, ev.RequestID, ev.ProjectID, ev.Kind, ev.OccurredAt, string(raw))
	return err
}

func validateRequestEventQuery(q *RequestEventQuery) error {
	if q.Limit == 0 {
		q.Limit = 100
	}
	if q.After < 0 || q.Limit < 1 || q.Limit > 500 {
		return domain.Invalid("invalid request event cursor or limit")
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
	return nil
}

func selectRequestEvents(ctx context.Context, tx *sql.Tx, q RequestEventQuery) (*sql.Rows, error) {
	switch {
	case q.RequestID != "" && q.ProjectID != "":
		return tx.QueryContext(ctx,
			`SELECT seq,event_id,request_id,project_id,kind,occurred_at,record
 FROM request_events WHERE request_id=? AND project_id=? AND seq>? ORDER BY seq LIMIT ?`,
			q.RequestID, q.ProjectID, q.After, q.Limit+1)
	case q.RequestID != "":
		return tx.QueryContext(ctx,
			`SELECT seq,event_id,request_id,project_id,kind,occurred_at,record
 FROM request_events WHERE request_id=? AND seq>? ORDER BY seq LIMIT ?`,
			q.RequestID, q.After, q.Limit+1)
	case q.ProjectID != "":
		return tx.QueryContext(ctx,
			`SELECT seq,event_id,request_id,project_id,kind,occurred_at,record
 FROM request_events WHERE project_id=? AND seq>? ORDER BY seq LIMIT ?`,
			q.ProjectID, q.After, q.Limit+1)
	default:
		return tx.QueryContext(ctx,
			`SELECT seq,event_id,request_id,project_id,kind,occurred_at,record
 FROM request_events WHERE seq>? ORDER BY seq LIMIT ?`,
			q.After, q.Limit+1)
	}
}

// RequestEvents returns a bounded, consistent page of durable autonomous
// request events strictly after q.After, optionally filtered by request_id
// and/or project_id.
func (s *Store) RequestEvents(ctx context.Context, q RequestEventQuery) (RequestEventPage, error) {
	page := RequestEventPage{Events: []domain.RequestEvent{}, NextAfter: q.After}
	if err := validateRequestEventQuery(&q); err != nil {
		return page, err
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return page, err
	}
	defer func() { _ = tx.Rollback() }()

	var high int64
	if err = tx.QueryRowContext(ctx, "SELECT instance_id,(SELECT coalesce(max(seq),0) FROM request_events) FROM metadata WHERE id=1").Scan(&page.InstanceID, &high); err != nil {
		return page, err
	}
	if (q.InstanceID != "" && q.InstanceID != page.InstanceID) || q.After > high {
		return page, &domain.Error{Code: "reset_required", Message: "event stream reset required"}
	}
	rows, err := selectRequestEvents(ctx, tx, q)
	if err != nil {
		return page, err
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		if len(page.Events) == q.Limit {
			page.HasMore = true
			break
		}
		var ev domain.RequestEvent
		var raw string
		if err = rows.Scan(&ev.Seq, &ev.EventID, &ev.RequestID, &ev.ProjectID, &ev.Kind, &ev.OccurredAt, &raw); err != nil {
			return page, err
		}
		if err = decodeRequestEventFromRow(page.InstanceID, &ev, raw); err != nil {
			return page, err
		}
		page.Events = append(page.Events, ev)
	}
	if err = rows.Err(); err != nil {
		return page, err
	}
	if err = rows.Close(); err != nil {
		return page, err
	}
	if page.HasMore {
		page.NextAfter = page.Events[len(page.Events)-1].Seq
	} else {
		page.NextAfter = max(q.After, high)
	}
	if err = tx.Commit(); err != nil && !errors.Is(err, sql.ErrTxDone) {
		return page, err
	}
	return page, nil
}
