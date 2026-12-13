package api

import (
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

func mountRequestNotifications(mux *http.ServeMux, s *store.Store) {
	mux.HandleFunc("PUT /acp/v1/requests/{request}/notification-binding", func(w http.ResponseWriter, r *http.Request) {
		handlePutNotificationBinding(w, r, s)
	})
	mux.HandleFunc("GET /acp/v1/requests/{request}/notification-binding", func(w http.ResponseWriter, r *http.Request) {
		handleGetNotificationBinding(w, r, s)
	})
	mux.HandleFunc("DELETE /acp/v1/requests/{request}/notification-binding", func(w http.ResponseWriter, r *http.Request) {
		handleDeleteNotificationBinding(w, r, s)
	})
	mux.HandleFunc("GET /acp/v1/notifications", func(w http.ResponseWriter, r *http.Request) {
		handleListNotifications(w, r, s)
	})
	mux.HandleFunc("GET /acp/v1/notifications/{notification}", func(w http.ResponseWriter, r *http.Request) {
		handleGetNotification(w, r, s)
	})
	mux.HandleFunc("POST /acp/v1/notifications/{notification}/claim", func(w http.ResponseWriter, r *http.Request) {
		handleClaimNotification(w, r, s)
	})
	mux.HandleFunc("POST /acp/v1/notifications/{notification}/attempts/{attempt}", func(w http.ResponseWriter, r *http.Request) {
		handleRecordNotificationAttempt(w, r, s)
	})
	mux.HandleFunc("POST /acp/v1/notifications/{notification}/confirm", func(w http.ResponseWriter, r *http.Request) {
		handleConfirmNotification(w, r, s)
	})
	mux.HandleFunc("POST /acp/v1/notifications/{notification}/resolve", func(w http.ResponseWriter, r *http.Request) {
		handleResolveNotification(w, r, s)
	})
}

func requireOwnerNoQuery(w http.ResponseWriter, r *http.Request) bool {
	if err := requireRequestOwner(r); err != nil {
		publicError(w, err)
		return false
	}
	if r.URL.RawQuery != "" {
		publicError(w, domain.Invalid("unknown request query"))
		return false
	}
	return true
}

func requireOwnerNoQueryMutation(w http.ResponseWriter, r *http.Request) (store.Mutation, bool) {
	if !requireOwnerNoQuery(w, r) {
		return store.Mutation{}, false
	}
	m, ok := resultMutation(r)
	if !ok {
		publicError(w, domain.Invalid("canonical Idempotency-Key required"))
		return store.Mutation{}, false
	}
	return m, true
}

func parseStrictQueryParams(r *http.Request) (url.Values, error) {
	if strings.Contains(r.URL.RawQuery, ";") {
		return nil, domain.Invalid("invalid request query")
	}
	params, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return nil, domain.Invalid("invalid request query")
	}
	for _, values := range params {
		if len(values) != 1 || values[0] == "" {
			return nil, domain.Invalid("invalid request query")
		}
	}
	return params, nil
}

func parseCanonicalPositiveInt64(raw string) (int64, error) {
	v, err := parseCanonicalNonNegInt64(raw)
	if err != nil || v < 1 {
		return 0, domain.Invalid("positive expected_version required")
	}
	return v, nil
}

func sendJSONValue(w http.ResponseWriter, value any, err error) {
	if err != nil {
		publicError(w, err)
		return
	}
	data, err := json.Marshal(value)
	if err != nil {
		publicError(w, err)
		return
	}
	send(w, http.StatusOK, data)
}

func sendStoreResult(w http.ResponseWriter, res store.Result, err error) {
	if err != nil {
		publicError(w, err)
		return
	}
	send(w, res.Status, res.Body)
}

func handlePutNotificationBinding(w http.ResponseWriter, r *http.Request, s *store.Store) {
	m, ok := requireOwnerNoQueryMutation(w, r)
	if !ok {
		return
	}
	reqID := r.PathValue("request")
	if !validCanonicalNonNilUUID(reqID) {
		publicError(w, domain.Invalid("canonical request UUID required"))
		return
	}
	var in store.PutNotificationBindingInput
	if !decodeResultJSON(w, r, &in, []string{"client", "session_id", "expected_version"}, []string{"client", "session_id"}) {
		return
	}
	res, err := s.PutNotificationBinding(r.Context(), reqID, m.Key, in)
	sendStoreResult(w, res, err)
}

func handleGetNotificationBinding(w http.ResponseWriter, r *http.Request, s *store.Store) {
	if !requireOwnerNoQuery(w, r) {
		return
	}
	reqID := r.PathValue("request")
	if !validCanonicalNonNilUUID(reqID) {
		publicError(w, domain.Invalid("canonical request UUID required"))
		return
	}
	binding, err := s.GetNotificationBinding(r.Context(), reqID)
	sendJSONValue(w, binding, err)
}

func handleDeleteNotificationBinding(w http.ResponseWriter, r *http.Request, s *store.Store) {
	if err := requireRequestOwner(r); err != nil {
		publicError(w, err)
		return
	}
	reqID := r.PathValue("request")
	if !validCanonicalNonNilUUID(reqID) {
		publicError(w, domain.Invalid("canonical request UUID required"))
		return
	}
	params, err := parseStrictQueryParams(r)
	if err != nil {
		publicError(w, err)
		return
	}
	var expectedVer *int64
	for name, values := range params {
		if name != "expected_version" {
			publicError(w, domain.Invalid("unknown request query"))
			return
		}
		v, err := parseCanonicalPositiveInt64(values[0])
		if err != nil {
			publicError(w, err)
			return
		}
		expectedVer = &v
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1))
	if err != nil || len(body) != 0 {
		publicError(w, domain.Invalid("request body must be empty"))
		return
	}
	m, ok := resultMutation(r)
	if !ok {
		publicError(w, domain.Invalid("canonical Idempotency-Key required"))
		return
	}
	res, err := s.DeleteNotificationBinding(r.Context(), reqID, m.Key, expectedVer)
	sendStoreResult(w, res, err)
}

func parseNotificationListQuery(r *http.Request) (store.NotificationQuery, error) {
	var q store.NotificationQuery
	params, err := parseStrictQueryParams(r)
	if err != nil {
		return q, err
	}
	for name, values := range params {
		if err := applyNotificationListParam(&q, name, values[0]); err != nil {
			return q, err
		}
	}
	return q, nil
}

func applyNotificationListParam(q *store.NotificationQuery, name, val string) error {
	switch name {
	case "request_id", "project_id", "binding_id":
		return applyNotificationUUIDParam(q, name, val)
	case "state":
		if !domain.ValidNotificationState(val) {
			return domain.Invalid("invalid notification state")
		}
		q.State = val
	case "kind":
		if !domain.ValidNotificationKind(val) {
			return domain.Invalid("invalid notification kind")
		}
		q.Kind = val
	case "active_only", "after", "limit":
		return applyNotificationPagingParam(q, name, val)
	default:
		return domain.Invalid("unknown notification query")
	}
	return nil
}

func applyNotificationUUIDParam(q *store.NotificationQuery, name, val string) error {
	if !validCanonicalNonNilUUID(val) {
		return domain.Invalid("canonical " + name + " UUID required")
	}
	switch name {
	case "request_id":
		q.RequestID = val
	case "project_id":
		q.ProjectID = val
	case "binding_id":
		q.BindingID = val
	}
	return nil
}

func applyNotificationPagingParam(q *store.NotificationQuery, name, val string) error {
	switch name {
	case "active_only":
		switch val {
		case "true":
			q.ActiveOnly = true
		case "false":
			q.ActiveOnly = false
		default:
			return domain.Invalid("invalid active_only boolean")
		}
	case "after":
		after, err := parseCanonicalNonNegInt64(val)
		if err != nil {
			return err
		}
		q.After = after
	case "limit":
		limit, err := strconv.Atoi(val)
		if err != nil || limit < 1 || limit > 500 || strconv.Itoa(limit) != val {
			return domain.Invalid("invalid notification limit")
		}
		q.Limit = limit
	}
	return nil
}

func handleListNotifications(w http.ResponseWriter, r *http.Request, s *store.Store) {
	if err := requireRequestOwner(r); err != nil {
		publicError(w, err)
		return
	}
	q, err := parseNotificationListQuery(r)
	if err != nil {
		publicError(w, err)
		return
	}
	page, err := s.ListNotifications(r.Context(), q)
	sendJSONValue(w, page, err)
}

func parseNotificationDetailQuery(r *http.Request) (store.NotificationDetailQuery, error) {
	var q store.NotificationDetailQuery
	params, err := parseStrictQueryParams(r)
	if err != nil {
		return q, err
	}
	for name, values := range params {
		val := values[0]
		switch name {
		case "attempts_after":
			after, err := strconv.Atoi(val)
			if err != nil || after < 0 || strconv.Itoa(after) != val {
				return q, domain.Invalid("invalid attempts_after cursor")
			}
			q.AttemptsAfter = after
		case "attempts_limit":
			limit, err := strconv.Atoi(val)
			if err != nil || limit < 0 || limit > 500 || strconv.Itoa(limit) != val {
				return q, domain.Invalid("invalid attempts_limit")
			}
			q.AttemptsLimit = limit
			q.HasAttemptsLimit = true
		default:
			return q, domain.Invalid("unknown notification query")
		}
	}
	return q, nil
}

func handleGetNotification(w http.ResponseWriter, r *http.Request, s *store.Store) {
	if err := requireRequestOwner(r); err != nil {
		publicError(w, err)
		return
	}
	notifID := r.PathValue("notification")
	if !validCanonicalNonNilUUID(notifID) {
		publicError(w, domain.Invalid("canonical notification UUID required"))
		return
	}
	q, err := parseNotificationDetailQuery(r)
	if err != nil {
		publicError(w, err)
		return
	}
	detail, err := s.GetNotificationPage(r.Context(), notifID, q)
	sendJSONValue(w, detail, err)
}

func handleClaimNotification(w http.ResponseWriter, r *http.Request, s *store.Store) {
	m, ok := requireOwnerNoQueryMutation(w, r)
	if !ok {
		return
	}
	notifID := r.PathValue("notification")
	if !validCanonicalNonNilUUID(notifID) {
		publicError(w, domain.Invalid("canonical notification UUID required"))
		return
	}
	var in store.ClaimNotificationInput
	if !decodeResultJSON(w, r, &in, []string{"expected_version", "binding_id", "session_id", "receiver_id"}, []string{"expected_version", "binding_id", "session_id"}) {
		return
	}
	res, err := s.ClaimNotification(r.Context(), notifID, m.Key, in)
	sendStoreResult(w, res, err)
}

func parseRecordNotificationAttemptJSON(w http.ResponseWriter, r *http.Request) (store.RecordNotificationAttemptInput, bool) {
	var raw struct {
		Outcome       string  `json:"outcome"`
		FailureReason *string `json:"failure_reason"`
		UnknownReason *string `json:"unknown_reason"`
	}
	if !decodeResultJSON(w, r, &raw, []string{"outcome", "failure_reason", "unknown_reason"}, []string{"outcome"}) {
		return store.RecordNotificationAttemptInput{}, false
	}
	in := store.RecordNotificationAttemptInput{Outcome: raw.Outcome}
	switch raw.Outcome {
	case domain.NotificationAttemptRetryableFailure:
		if raw.FailureReason == nil || raw.UnknownReason != nil {
			publicError(w, domain.Invalid("failure_reason required and unknown_reason invalid for retryable_failure"))
			return store.RecordNotificationAttemptInput{}, false
		}
		in.FailureReason = *raw.FailureReason
	case domain.NotificationAttemptUnknown:
		if raw.FailureReason != nil {
			publicError(w, domain.Invalid("failure_reason is only valid for retryable_failure"))
			return store.RecordNotificationAttemptInput{}, false
		}
		if raw.UnknownReason != nil {
			if *raw.UnknownReason == "" {
				publicError(w, domain.Invalid("invalid unknown_reason"))
				return store.RecordNotificationAttemptInput{}, false
			}
			in.UnknownReason = *raw.UnknownReason
		}
	case domain.NotificationAttemptQueued, domain.NotificationAttemptConfirmed:
		if raw.FailureReason != nil || raw.UnknownReason != nil {
			publicError(w, domain.Invalid("failure_reason and unknown_reason are invalid for this outcome"))
			return store.RecordNotificationAttemptInput{}, false
		}
	default:
		publicError(w, domain.Invalid("invalid attempt outcome"))
		return store.RecordNotificationAttemptInput{}, false
	}
	return in, true
}

func handleRecordNotificationAttempt(w http.ResponseWriter, r *http.Request, s *store.Store) {
	m, ok := requireOwnerNoQueryMutation(w, r)
	if !ok {
		return
	}
	notifID := r.PathValue("notification")
	attemptID := r.PathValue("attempt")
	if !validCanonicalNonNilUUID(notifID) || !validCanonicalNonNilUUID(attemptID) {
		publicError(w, domain.Invalid("canonical notification and attempt UUIDs required"))
		return
	}
	in, ok := parseRecordNotificationAttemptJSON(w, r)
	if !ok {
		return
	}
	res, err := s.RecordNotificationAttempt(r.Context(), notifID, attemptID, m.Key, in)
	sendStoreResult(w, res, err)
}

func handleConfirmNotification(w http.ResponseWriter, r *http.Request, s *store.Store) {
	m, ok := requireOwnerNoQueryMutation(w, r)
	if !ok {
		return
	}
	notifID := r.PathValue("notification")
	if !validCanonicalNonNilUUID(notifID) {
		publicError(w, domain.Invalid("canonical notification UUID required"))
		return
	}
	var in store.ConfirmNotificationInput
	if !decodeResultJSON(w, r, &in, []string{"expected_version"}, []string{"expected_version"}) {
		return
	}
	res, err := s.ConfirmNotification(r.Context(), notifID, m.Key, in)
	sendStoreResult(w, res, err)
}

func handleResolveNotification(w http.ResponseWriter, r *http.Request, s *store.Store) {
	m, ok := requireOwnerNoQueryMutation(w, r)
	if !ok {
		return
	}
	notifID := r.PathValue("notification")
	if !validCanonicalNonNilUUID(notifID) {
		publicError(w, domain.Invalid("canonical notification UUID required"))
		return
	}
	var in store.ResolveNotificationInput
	if !decodeResultJSON(w, r, &in, []string{"action", "expected_version"}, []string{"action", "expected_version"}) {
		return
	}
	res, err := s.ResolveNotification(r.Context(), notifID, m.Key, in)
	sendStoreResult(w, res, err)
}
