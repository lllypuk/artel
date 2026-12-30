package api

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

func requireRequestOwner(r *http.Request) error {
	secret, _ := r.Context().Value(requestSecretKey{}).(string)
	denied := &domain.Error{Code: "unauthorized", Message: "owner credential required"}
	auth := r.Header.Values("Authorization")
	if secret == "" || len(auth) != 1 || len(r.Header.Values("X-Artel-Participant")) != 0 || len(r.Header.Values("X-Artel-Claim")) != 0 {
		return denied
	}
	bearer, ok := strings.CutPrefix(auth[0], "Bearer ")
	if !ok || bearer == "" || subtle.ConstantTimeCompare([]byte(bearer), []byte(secret)) != 1 {
		return denied
	}
	return nil
}

func validCanonicalNonNilUUID(s string) bool {
	u, err := uuid.Parse(s)
	return err == nil && u != uuid.Nil() && u.String() == s
}

func parseCanonicalNonNegInt64(raw string) (int64, error) {
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || v < 0 || strconv.FormatInt(v, 10) != raw {
		return 0, domain.Invalid("invalid event cursor")
	}
	return v, nil
}

func parseRequestEventQuery(r *http.Request, stream bool) (store.RequestEventQuery, error) {
	var q store.RequestEventQuery
	if strings.Contains(r.URL.RawQuery, ";") {
		return q, domain.Invalid("invalid request query")
	}
	params, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return q, domain.Invalid("invalid request query")
	}
	for name, values := range params {
		if len(values) != 1 {
			return q, domain.Invalid("invalid request query")
		}
		if err := applyRequestEventParam(&q, name, values[0], stream); err != nil {
			return q, err
		}
	}
	if stream {
		lastIDs := r.Header.Values("Last-Event-ID")
		if len(lastIDs) > 1 {
			return q, domain.Invalid("duplicate Last-Event-ID header")
		}
		if len(lastIDs) == 1 && lastIDs[0] != "" {
			after, err := parseCanonicalNonNegInt64(lastIDs[0])
			if err != nil {
				return q, domain.Invalid("invalid Last-Event-ID header")
			}
			q.After = after
		}
	}
	return q, nil
}

func applyRequestEventParam(q *store.RequestEventQuery, name, val string, stream bool) error {
	switch name {
	case "instance_id":
		if !validCanonicalNonNilUUID(val) {
			return domain.Invalid("canonical instance_id UUID required")
		}
		q.InstanceID = val
	case "request_id":
		if !validCanonicalNonNilUUID(val) {
			return domain.Invalid("canonical request_id UUID required")
		}
		q.RequestID = val
	case "project_id":
		if !validCanonicalNonNilUUID(val) {
			return domain.Invalid("canonical project_id UUID required")
		}
		q.ProjectID = val
	case "after":
		after, err := parseCanonicalNonNegInt64(val)
		if err != nil {
			return err
		}
		q.After = after
	case "limit":
		if stream {
			return domain.Invalid("limit is unavailable on stream")
		}
		limit, err := strconv.Atoi(val)
		if err != nil || limit < 1 || limit > 500 || strconv.Itoa(limit) != val {
			return domain.Invalid("invalid event limit")
		}
		q.Limit = limit
	default:
		return domain.Invalid("unknown request event query")
	}
	return nil
}

func handleRequestEvents(w http.ResponseWriter, r *http.Request, s *store.Store) {
	if err := requireRequestOwner(r); err != nil {
		publicError(w, err)
		return
	}
	q, err := parseRequestEventQuery(r, false)
	if err != nil {
		publicError(w, err)
		return
	}
	page, err := s.RequestEvents(r.Context(), q)
	if err != nil {
		publicError(w, err)
		return
	}
	data, err := json.Marshal(page)
	if err != nil {
		publicError(w, err)
		return
	}
	send(w, http.StatusOK, data)
}

func parseRequestEventDeliveryQuery(r *http.Request) (store.RequestEventDeliveryQuery, error) {
	var q store.RequestEventDeliveryQuery
	params, err := parseStrictQueryParams(r)
	if err != nil {
		return q, err
	}
	for name, values := range params {
		if err := applyRequestEventDeliveryParam(&q, name, values[0]); err != nil {
			return q, err
		}
	}
	if !domain.ValidEventConsumer(q.Consumer) {
		return q, domain.Invalid("canonical consumer identifier required")
	}
	return q, nil
}

func applyRequestEventDeliveryParam(q *store.RequestEventDeliveryQuery, name, val string) error {
	switch name {
	case "consumer":
		if !domain.ValidEventConsumer(val) {
			return domain.Invalid("canonical consumer identifier required")
		}
		q.Consumer = val
	case "state":
		if !domain.ValidEventDeliveryState(val) {
			return domain.Invalid("invalid delivery state filter")
		}
		q.State = val
	case "kind":
		parts := strings.Split(val, ",")
		for _, part := range parts {
			if part == "" || !domain.ValidRequestEventKind(part) {
				return domain.Invalid("invalid request event kind filter")
			}
		}
		q.Kinds = parts
	case "instance_id", "request_id", "project_id", "after", "limit":
		var base store.RequestEventQuery
		if err := applyRequestEventParam(&base, name, val, false); err != nil {
			return err
		}
		if base.InstanceID != "" {
			q.InstanceID = base.InstanceID
		}
		if base.RequestID != "" {
			q.RequestID = base.RequestID
		}
		if base.ProjectID != "" {
			q.ProjectID = base.ProjectID
		}
		if name == "after" {
			q.After = base.After
		}
		if name == "limit" {
			q.Limit = base.Limit
		}
	default:
		return domain.Invalid("unknown request event delivery query")
	}
	return nil
}

func handleRequestEventDeliveries(w http.ResponseWriter, r *http.Request, s *store.Store) {
	if err := requireRequestOwner(r); err != nil {
		publicError(w, err)
		return
	}
	q, err := parseRequestEventDeliveryQuery(r)
	if err != nil {
		publicError(w, err)
		return
	}
	page, err := s.ListRequestEventDeliveries(r.Context(), q)
	if err != nil {
		publicError(w, err)
		return
	}
	data, err := json.Marshal(page)
	if err != nil {
		publicError(w, err)
		return
	}
	send(w, http.StatusOK, data)
}

func handleConfirmRequestEventDelivery(w http.ResponseWriter, r *http.Request, s *store.Store) {
	m, ok := requireOwnerNoQueryMutation(w, r)
	if !ok {
		return
	}
	eventID := r.PathValue("event")
	if !validCanonicalNonNilUUID(eventID) {
		publicError(w, domain.Invalid("canonical event UUID required"))
		return
	}
	var in store.ConfirmEventDeliveryInput
	if !decodeResultJSON(w, r, &in, []string{"consumer", "instance_id", "delivery_ref"}, []string{"consumer"}) {
		return
	}
	res, err := s.ConfirmRequestEventDelivery(r.Context(), eventID, m.Key, in)
	sendStoreResult(w, res, err)
}

func handleRequestStream(serverCtx context.Context, w http.ResponseWriter, r *http.Request, s *store.Store) {
	if err := requireRequestOwner(r); err != nil {
		publicError(w, err)
		return
	}
	q, err := parseRequestEventQuery(r, true)
	if err != nil {
		publicError(w, err)
		return
	}
	q.Limit = 100
	page, err := s.RequestEvents(r.Context(), q)
	if err != nil {
		publicError(w, err)
		return
	}
	q.InstanceID = page.InstanceID
	rc := http.NewResponseController(w)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Artel-Instance-ID", page.InstanceID)
	if !writeSSEComment(w, rc, ": connected\n\n") {
		return
	}
	poll := time.NewTicker(100 * time.Millisecond)
	defer poll.Stop()
	heartbeat := time.NewTicker(15 * time.Second)
	defer heartbeat.Stop()
	for {
		if !writeRequestEventPage(w, rc, page) {
			return
		}
		q.After = page.NextAfter
		if page.HasMore {
			page, err = s.RequestEvents(r.Context(), q)
			if err != nil {
				return
			}
			continue
		}
		if !waitRequestStreamTick(serverCtx, r.Context(), w, rc, poll.C, heartbeat.C) {
			return
		}
		page, err = s.RequestEvents(r.Context(), q)
		if err != nil {
			return
		}
	}
}

func waitRequestStreamTick(serverCtx, reqCtx context.Context, w http.ResponseWriter, rc *http.ResponseController, pollC, heartbeatC <-chan time.Time) bool {
	for {
		select {
		case <-serverCtx.Done():
			return false
		case <-reqCtx.Done():
			return false
		case <-heartbeatC:
			if !writeSSEComment(w, rc, ": heartbeat\n\n") {
				return false
			}
		case <-pollC:
			return true
		}
	}
}

func writeSSEComment(w http.ResponseWriter, rc *http.ResponseController, comment string) bool {
	if err := rc.SetWriteDeadline(time.Now().Add(streamWriteTimeout)); err != nil {
		return false
	}
	// #nosec G705 -- Static text/event-stream comment frame; no user data.
	if _, err := fmt.Fprint(w, comment); err != nil {
		return false
	}
	return rc.Flush() == nil
}

func writeRequestEventPage(w http.ResponseWriter, rc *http.ResponseController, page store.RequestEventPage) bool {
	for _, event := range page.Events {
		data, err := json.Marshal(event)
		if err != nil {
			return false
		}
		if err := rc.SetWriteDeadline(time.Now().Add(streamWriteTimeout)); err != nil {
			return false
		}
		// #nosec G705 -- text/event-stream with JSON-encoded validated metadata; no HTML or raw user text.
		if _, err := fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n", event.Seq, event.Kind, data); err != nil {
			return false
		}
		if err := rc.Flush(); err != nil {
			return false
		}
	}
	return true
}
