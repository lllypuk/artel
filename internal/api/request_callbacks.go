package api

import (
	"io"
	"net/http"
	"strconv"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

func mountRequestCallbacks(mux *http.ServeMux, s *store.Store) {
	mux.HandleFunc("PUT /acp/v1/requests/{request}/callback-binding", func(w http.ResponseWriter, r *http.Request) {
		handlePutCallbackBinding(w, r, s)
	})
	mux.HandleFunc("GET /acp/v1/requests/{request}/callback-binding", func(w http.ResponseWriter, r *http.Request) {
		handleGetCallbackBinding(w, r, s)
	})
	mux.HandleFunc("DELETE /acp/v1/requests/{request}/callback-binding", func(w http.ResponseWriter, r *http.Request) {
		handleDeleteCallbackBinding(w, r, s)
	})
	mux.HandleFunc("GET /acp/v1/callbacks", func(w http.ResponseWriter, r *http.Request) {
		handleListCallbacks(w, r, s)
	})
	mux.HandleFunc("GET /acp/v1/callbacks/{callback}", func(w http.ResponseWriter, r *http.Request) {
		handleGetCallback(w, r, s)
	})
	mux.HandleFunc("POST /acp/v1/callbacks/{callback}/claim", func(w http.ResponseWriter, r *http.Request) {
		handleClaimCallback(w, r, s)
	})
	mux.HandleFunc("POST /acp/v1/callbacks/{callback}/attempts/{attempt}", func(w http.ResponseWriter, r *http.Request) {
		handleRecordCallbackAttempt(w, r, s)
	})
	mux.HandleFunc("POST /acp/v1/callbacks/{callback}/ack", func(w http.ResponseWriter, r *http.Request) {
		handleAckCallback(w, r, s)
	})
	mux.HandleFunc("POST /acp/v1/callbacks/{callback}/confirm-reply", func(w http.ResponseWriter, r *http.Request) {
		handleConfirmCallbackReply(w, r, s)
	})
	mux.HandleFunc("POST /acp/v1/callbacks/{callback}/resolve", func(w http.ResponseWriter, r *http.Request) {
		handleResolveCallback(w, r, s)
	})
}

func handlePutCallbackBinding(w http.ResponseWriter, r *http.Request, s *store.Store) {
	m, ok := requireOwnerNoQueryMutation(w, r)
	if !ok {
		return
	}
	reqID := r.PathValue("request")
	if !validCanonicalNonNilUUID(reqID) {
		publicError(w, domain.Invalid("canonical request UUID required"))
		return
	}
	var in store.PutCallbackBindingInput
	if !decodeResultJSON(w, r, &in, []string{"client", "conversation_id", "expected_version"}, []string{"client", "conversation_id"}) {
		return
	}
	res, err := s.PutCallbackBinding(r.Context(), reqID, m.Key, in)
	sendStoreResult(w, res, err)
}

func handleGetCallbackBinding(w http.ResponseWriter, r *http.Request, s *store.Store) {
	if !requireOwnerNoQuery(w, r) {
		return
	}
	reqID := r.PathValue("request")
	if !validCanonicalNonNilUUID(reqID) {
		publicError(w, domain.Invalid("canonical request UUID required"))
		return
	}
	binding, err := s.GetCallbackBinding(r.Context(), reqID)
	sendJSONValue(w, binding, err)
}

func handleDeleteCallbackBinding(w http.ResponseWriter, r *http.Request, s *store.Store) {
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
	res, err := s.DeleteCallbackBinding(r.Context(), reqID, m.Key, expectedVer)
	sendStoreResult(w, res, err)
}

func parseCallbackListQuery(r *http.Request) (store.CallbackQuery, error) {
	var q store.CallbackQuery
	params, err := parseStrictQueryParams(r)
	if err != nil {
		return q, err
	}
	for name, values := range params {
		if err := applyCallbackListParam(&q, name, values[0]); err != nil {
			return q, err
		}
	}
	return q, nil
}

func applyCallbackListParam(q *store.CallbackQuery, name, val string) error {
	switch name {
	case "request_id", "project_id", "binding_id":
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
	case "state":
		if !domain.ValidCallbackState(val) {
			return domain.Invalid("invalid callback state")
		}
		q.State = val
	case "kind":
		if !domain.ValidCallbackKind(val) {
			return domain.Invalid("invalid callback kind")
		}
		q.Kind = val
	case "active_only", "after", "limit":
		return applyCallbackPagingParam(q, name, val)
	default:
		return domain.Invalid("unknown callback query")
	}
	return nil
}

func applyCallbackPagingParam(q *store.CallbackQuery, name, val string) error {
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
			return domain.Invalid("invalid callback limit")
		}
		q.Limit = limit
	}
	return nil
}

func handleListCallbacks(w http.ResponseWriter, r *http.Request, s *store.Store) {
	if err := requireRequestOwner(r); err != nil {
		publicError(w, err)
		return
	}
	q, err := parseCallbackListQuery(r)
	if err != nil {
		publicError(w, err)
		return
	}
	page, err := s.ListCallbacks(r.Context(), q)
	sendJSONValue(w, page, err)
}

func parseCallbackDetailQuery(r *http.Request) (store.CallbackDetailQuery, error) {
	var q store.CallbackDetailQuery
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
			return q, domain.Invalid("unknown callback query")
		}
	}
	return q, nil
}

func handleGetCallback(w http.ResponseWriter, r *http.Request, s *store.Store) {
	if err := requireRequestOwner(r); err != nil {
		publicError(w, err)
		return
	}
	cbID := r.PathValue("callback")
	if !validCanonicalNonNilUUID(cbID) {
		publicError(w, domain.Invalid("canonical callback UUID required"))
		return
	}
	q, err := parseCallbackDetailQuery(r)
	if err != nil {
		publicError(w, err)
		return
	}
	detail, err := s.GetCallbackPage(r.Context(), cbID, q)
	sendJSONValue(w, detail, err)
}

func handleClaimCallback(w http.ResponseWriter, r *http.Request, s *store.Store) {
	m, ok := requireOwnerNoQueryMutation(w, r)
	if !ok {
		return
	}
	cbID := r.PathValue("callback")
	if !validCanonicalNonNilUUID(cbID) {
		publicError(w, domain.Invalid("canonical callback UUID required"))
		return
	}
	var in store.ClaimCallbackInput
	if !decodeResultJSON(w, r, &in, []string{"expected_version", "binding_id", "conversation_id", "receiver_id"}, []string{"expected_version", "binding_id", "conversation_id"}) {
		return
	}
	res, err := s.ClaimCallback(r.Context(), cbID, m.Key, in)
	sendStoreResult(w, res, err)
}

func parseRecordCallbackAttemptJSON(w http.ResponseWriter, r *http.Request) (store.RecordCallbackAttemptInput, bool) {
	var raw struct {
		Outcome       string  `json:"outcome"`
		ClientRef     *string `json:"client_ref"`
		FailureReason *string `json:"failure_reason"`
		UnknownReason *string `json:"unknown_reason"`
	}
	if !decodeResultJSON(w, r, &raw, []string{"outcome", "client_ref", "failure_reason", "unknown_reason"}, []string{"outcome"}) {
		return store.RecordCallbackAttemptInput{}, false
	}
	in := store.RecordCallbackAttemptInput{Outcome: raw.Outcome}
	switch raw.Outcome {
	case domain.CallbackAttemptRetryableFailure:
		if raw.FailureReason == nil || raw.UnknownReason != nil || raw.ClientRef != nil {
			publicError(w, domain.Invalid("failure_reason required and other fields invalid for retryable_failure"))
			return store.RecordCallbackAttemptInput{}, false
		}
		in.FailureReason = *raw.FailureReason
	case domain.CallbackAttemptUnsupportedClient:
		if raw.UnknownReason != nil || raw.ClientRef != nil {
			publicError(w, domain.Invalid("unknown_reason and client_ref are invalid for unsupported_client"))
			return store.RecordCallbackAttemptInput{}, false
		}
		if raw.FailureReason != nil {
			in.FailureReason = *raw.FailureReason
		}
	case domain.CallbackAttemptUnknown:
		if raw.FailureReason != nil || raw.ClientRef != nil {
			publicError(w, domain.Invalid("failure_reason and client_ref are invalid for unknown outcome"))
			return store.RecordCallbackAttemptInput{}, false
		}
		if raw.UnknownReason != nil {
			if *raw.UnknownReason == "" {
				publicError(w, domain.Invalid("invalid unknown_reason"))
				return store.RecordCallbackAttemptInput{}, false
			}
			in.UnknownReason = *raw.UnknownReason
		}
	case domain.CallbackAttemptAccepted:
		if raw.FailureReason != nil || raw.UnknownReason != nil {
			publicError(w, domain.Invalid("failure_reason and unknown_reason are invalid for accepted outcome"))
			return store.RecordCallbackAttemptInput{}, false
		}
		if raw.ClientRef != nil {
			in.ClientRef = *raw.ClientRef
		}
	default:
		publicError(w, domain.Invalid("invalid attempt outcome"))
		return store.RecordCallbackAttemptInput{}, false
	}
	return in, true
}

func handleRecordCallbackAttempt(w http.ResponseWriter, r *http.Request, s *store.Store) {
	m, ok := requireOwnerNoQueryMutation(w, r)
	if !ok {
		return
	}
	cbID := r.PathValue("callback")
	attemptID := r.PathValue("attempt")
	if !validCanonicalNonNilUUID(cbID) || !validCanonicalNonNilUUID(attemptID) {
		publicError(w, domain.Invalid("canonical callback and attempt UUIDs required"))
		return
	}
	in, ok := parseRecordCallbackAttemptJSON(w, r)
	if !ok {
		return
	}
	res, err := s.RecordCallbackAttempt(r.Context(), cbID, attemptID, m.Key, in)
	sendStoreResult(w, res, err)
}

func handleAckCallback(w http.ResponseWriter, r *http.Request, s *store.Store) {
	m, ok := requireOwnerNoQueryMutation(w, r)
	if !ok {
		return
	}
	cbID := r.PathValue("callback")
	if !validCanonicalNonNilUUID(cbID) {
		publicError(w, domain.Invalid("canonical callback UUID required"))
		return
	}
	var in store.AckCallbackInput
	if !decodeResultJSON(w, r, &in, []string{"expected_version"}, []string{"expected_version"}) {
		return
	}
	res, err := s.AckCallbackProcessing(r.Context(), cbID, m.Key, in)
	sendStoreResult(w, res, err)
}

func handleConfirmCallbackReply(w http.ResponseWriter, r *http.Request, s *store.Store) {
	m, ok := requireOwnerNoQueryMutation(w, r)
	if !ok {
		return
	}
	cbID := r.PathValue("callback")
	if !validCanonicalNonNilUUID(cbID) {
		publicError(w, domain.Invalid("canonical callback UUID required"))
		return
	}
	var in store.ConfirmCallbackReplyInput
	if !decodeResultJSON(w, r, &in, []string{"expected_version"}, []string{"expected_version"}) {
		return
	}
	res, err := s.ConfirmCallbackReply(r.Context(), cbID, m.Key, in)
	sendStoreResult(w, res, err)
}

func handleResolveCallback(w http.ResponseWriter, r *http.Request, s *store.Store) {
	m, ok := requireOwnerNoQueryMutation(w, r)
	if !ok {
		return
	}
	cbID := r.PathValue("callback")
	if !validCanonicalNonNilUUID(cbID) {
		publicError(w, domain.Invalid("canonical callback UUID required"))
		return
	}
	var in store.ResolveCallbackInput
	if !decodeResultJSON(w, r, &in, []string{"action", "expected_version"}, []string{"action", "expected_version"}) {
		return
	}
	res, err := s.ResolveCallback(r.Context(), cbID, m.Key, in)
	sendStoreResult(w, res, err)
}
