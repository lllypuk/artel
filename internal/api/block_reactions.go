package api

import (
	"context"
	"crypto/subtle"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/store"
)

func mountBlockReactions(serverCtx context.Context, mux *http.ServeMux, s *store.Store) {
	// Owner-only opt-in binding management and status/recommendation inspection.
	mux.HandleFunc("POST /acp/v1/requests/{request}/block-reaction-bindings", func(w http.ResponseWriter, r *http.Request) {
		handleCreateBlockReactionBinding(w, r, s)
	})
	mux.HandleFunc("GET /acp/v1/requests/{request}/block-reaction-bindings", func(w http.ResponseWriter, r *http.Request) {
		handleListBlockReactionBindings(w, r, s)
	})
	mux.HandleFunc("GET /acp/v1/block-reaction-bindings/{binding}", func(w http.ResponseWriter, r *http.Request) {
		handleGetBlockReactionBinding(w, r, s)
	})
	mux.HandleFunc("DELETE /acp/v1/block-reaction-bindings/{binding}", func(w http.ResponseWriter, r *http.Request) {
		handleRevokeBlockReactionBinding(w, r, s)
	})
	mux.HandleFunc("GET /acp/v1/block-reactions", func(w http.ResponseWriter, r *http.Request) {
		handleListBlockReactions(w, r, s)
	})
	mux.HandleFunc("GET /acp/v1/block-reactions/{reaction}", func(w http.ResponseWriter, r *http.Request) {
		handleGetBlockReaction(w, r, s)
	})
	mux.HandleFunc("POST /acp/v1/block-reactions/{reaction}/resolve", func(w http.ResponseWriter, r *http.Request) {
		handleResolveBlockReaction(w, r, s)
	})

	// Strictly binding-scoped external recipient endpoints (no owner/ACP permissions).
	mux.HandleFunc("GET /acp/v1/block-reaction-bindings/{binding}/events", func(w http.ResponseWriter, r *http.Request) {
		handleScopedBlockReactionEvents(w, r, s)
	})
	mux.HandleFunc("GET /acp/v1/block-reaction-bindings/{binding}/stream", func(w http.ResponseWriter, r *http.Request) {
		handleScopedBlockReactionStream(serverCtx, w, r, s)
	})
	mux.HandleFunc("GET /acp/v1/block-reaction-bindings/{binding}/reactions", func(w http.ResponseWriter, r *http.Request) {
		handleListScopedBlockReactions(w, r, s)
	})
	mux.HandleFunc("GET /acp/v1/block-reaction-bindings/{binding}/reactions/{reaction}", func(w http.ResponseWriter, r *http.Request) {
		handleGetScopedBlockReaction(w, r, s)
	})
	mux.HandleFunc("GET /acp/v1/block-reaction-bindings/{binding}/reactions/{reaction}/context", func(w http.ResponseWriter, r *http.Request) {
		handleGetScopedBlockReactionContext(w, r, s)
	})
	mux.HandleFunc("POST /acp/v1/block-reaction-bindings/{binding}/reactions/{reaction}/ack", func(w http.ResponseWriter, r *http.Request) {
		handleAckBlockReaction(w, r, s)
	})
	mux.HandleFunc("POST /acp/v1/block-reaction-bindings/{binding}/reactions/{reaction}/start", func(w http.ResponseWriter, r *http.Request) {
		handleStartBlockReaction(w, r, s)
	})
	mux.HandleFunc("POST /acp/v1/block-reaction-bindings/{binding}/reactions/{reaction}/attempts/{attempt}", func(w http.ResponseWriter, r *http.Request) {
		handleRecordBlockReactionAttempt(w, r, s)
	})
}

func extractScopedBlockReactionVerifier(r *http.Request) (string, error) {
	ownerSecret, _ := r.Context().Value(requestSecretKey{}).(string)
	denied := &domain.Error{Code: "unauthorized", Message: "valid block reaction credential required"}
	auth := r.Header.Values("Authorization")
	if ownerSecret == "" || len(auth) != 1 || len(r.Header.Values("X-Artel-Participant")) != 0 {
		return "", denied
	}
	const prefix = "Bearer "
	if len(auth[0]) <= len(prefix) || auth[0][:len(prefix)] != prefix {
		return "", denied
	}
	raw := auth[0][len(prefix):]
	if !local.ValidBlockReactionToken(raw) || subtle.ConstantTimeCompare([]byte(raw), []byte(ownerSecret)) == 1 {
		return "", denied
	}
	return local.TokenVerifier(raw), nil
}

func requireScopedBlockReactionAuth(w http.ResponseWriter, r *http.Request, s *store.Store) (bindingID, verifier string, ok bool) {
	verifier, err := extractScopedBlockReactionVerifier(r)
	if err != nil {
		publicError(w, err)
		return "", "", false
	}
	bindingID = r.PathValue("binding")
	if !validCanonicalNonNilUUID(bindingID) {
		publicError(w, domain.Invalid("canonical binding UUID required"))
		return "", "", false
	}
	if _, err := s.AuthenticateBlockReactionBinding(r.Context(), bindingID, verifier); err != nil {
		publicError(w, err)
		return "", "", false
	}
	return bindingID, verifier, true
}

func requireScopedBlockReactionMutation(w http.ResponseWriter, r *http.Request, s *store.Store) (bindingID, verifier string, m store.Mutation, ok bool) {
	bindingID, verifier, authed := requireScopedBlockReactionAuth(w, r, s)
	if !authed {
		return "", "", store.Mutation{}, false
	}
	if r.URL.RawQuery != "" {
		publicError(w, domain.Invalid("unknown request query"))
		return "", "", store.Mutation{}, false
	}
	m, hasKey := resultMutation(r)
	if !hasKey {
		publicError(w, domain.Invalid("canonical Idempotency-Key required"))
		return "", "", store.Mutation{}, false
	}
	return bindingID, verifier, m, true
}

func handleCreateBlockReactionBinding(w http.ResponseWriter, r *http.Request, s *store.Store) {
	m, ok := requireOwnerNoQueryMutation(w, r)
	if !ok {
		return
	}
	reqID := r.PathValue("request")
	if !validCanonicalNonNilUUID(reqID) {
		publicError(w, domain.Invalid("canonical request UUID required"))
		return
	}
	var in store.CreateBlockReactionBindingInput
	if !decodeResultJSON(w, r, &in, []string{"recipient_id", "token_verifier"}, []string{"recipient_id", "token_verifier"}) {
		return
	}
	ownerSecret, _ := r.Context().Value(requestSecretKey{}).(string)
	if ownerSecret != "" && subtle.ConstantTimeCompare([]byte(in.TokenVerifier), []byte(local.TokenVerifier(ownerSecret))) == 1 {
		publicError(w, domain.Invalid("token_verifier must not match owner credential"))
		return
	}
	res, err := s.CreateBlockReactionBinding(r.Context(), reqID, m.Key, in)
	sendStoreResult(w, res, err)
}

func parseBlockReactionBindingListQuery(r *http.Request) (store.BlockReactionBindingQuery, error) {
	var q store.BlockReactionBindingQuery
	params, err := parseStrictQueryParams(r)
	if err != nil {
		return q, err
	}
	for name, values := range params {
		val := values[0]
		switch name {
		case "status":
			if !domain.ValidBlockReactionBindingStatus(val) {
				return q, domain.Invalid("invalid binding status")
			}
			q.Status = val
		case "recipient_id":
			if !domain.ValidBlockReactionRecipientID(val) {
				return q, domain.Invalid("invalid recipient_id")
			}
			q.RecipientID = val
		case "after":
			after, err := parseCanonicalNonNegInt64(val)
			if err != nil {
				return q, err
			}
			q.After = after
		case "limit":
			limit, err := strconv.Atoi(val)
			if err != nil || limit < 1 || limit > 500 || strconv.Itoa(limit) != val {
				return q, domain.Invalid("invalid binding limit")
			}
			q.Limit = limit
		default:
			return q, domain.Invalid("unknown binding query")
		}
	}
	return q, nil
}

func handleListBlockReactionBindings(w http.ResponseWriter, r *http.Request, s *store.Store) {
	if err := requireRequestOwner(r); err != nil {
		publicError(w, err)
		return
	}
	reqID := r.PathValue("request")
	if !validCanonicalNonNilUUID(reqID) {
		publicError(w, domain.Invalid("canonical request UUID required"))
		return
	}
	q, err := parseBlockReactionBindingListQuery(r)
	if err != nil {
		publicError(w, err)
		return
	}
	page, err := s.ListBlockReactionBindings(r.Context(), reqID, q)
	sendJSONValue(w, page, err)
}

func handleGetBlockReactionBinding(w http.ResponseWriter, r *http.Request, s *store.Store) {
	if !requireOwnerNoQuery(w, r) {
		return
	}
	bindingID := r.PathValue("binding")
	if !validCanonicalNonNilUUID(bindingID) {
		publicError(w, domain.Invalid("canonical binding UUID required"))
		return
	}
	b, err := s.GetBlockReactionBinding(r.Context(), bindingID)
	sendJSONValue(w, b, err)
}

func handleRevokeBlockReactionBinding(w http.ResponseWriter, r *http.Request, s *store.Store) {
	if err := requireRequestOwner(r); err != nil {
		publicError(w, err)
		return
	}
	bindingID := r.PathValue("binding")
	if !validCanonicalNonNilUUID(bindingID) {
		publicError(w, domain.Invalid("canonical binding UUID required"))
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
	res, err := s.RevokeBlockReactionBinding(r.Context(), bindingID, m.Key, expectedVer)
	sendStoreResult(w, res, err)
}

func parseBlockReactionListQuery(r *http.Request, scoped bool) (store.BlockReactionQuery, error) {
	var q store.BlockReactionQuery
	params, err := parseStrictQueryParams(r)
	if err != nil {
		return q, err
	}
	for name, values := range params {
		if err := applyBlockReactionListParam(&q, name, values[0], scoped); err != nil {
			return q, err
		}
	}
	return q, nil
}

func applyBlockReactionListParam(q *store.BlockReactionQuery, name, val string, scoped bool) error {
	switch name {
	case "request_id", "project_id", "binding_id":
		if scoped {
			return domain.Invalid("unknown reaction query")
		}
		return applyBlockReactionUUIDParam(q, name, val)
	case "recipient_id":
		if scoped {
			return domain.Invalid("unknown reaction query")
		}
		if !domain.ValidBlockReactionRecipientID(val) {
			return domain.Invalid("invalid recipient_id")
		}
		q.RecipientID = val
	case "state":
		if !domain.ValidBlockReactionState(val) {
			return domain.Invalid("invalid reaction state")
		}
		q.State = val
	case "active_only", "after", "limit":
		return applyBlockReactionPagingParam(q, name, val)
	default:
		return domain.Invalid("unknown reaction query")
	}
	return nil
}

func applyBlockReactionUUIDParam(q *store.BlockReactionQuery, name, val string) error {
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

func applyBlockReactionPagingParam(q *store.BlockReactionQuery, name, val string) error {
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
			return domain.Invalid("invalid reaction limit")
		}
		q.Limit = limit
	}
	return nil
}

func handleListBlockReactions(w http.ResponseWriter, r *http.Request, s *store.Store) {
	if err := requireRequestOwner(r); err != nil {
		publicError(w, err)
		return
	}
	q, err := parseBlockReactionListQuery(r, false)
	if err != nil {
		publicError(w, err)
		return
	}
	page, err := s.ListBlockReactions(r.Context(), q)
	sendJSONValue(w, page, err)
}

func parseBlockReactionDetailQuery(r *http.Request) (store.BlockReactionDetailQuery, error) {
	nq, err := parseNotificationDetailQuery(r)
	if err != nil {
		return store.BlockReactionDetailQuery{}, err
	}
	return store.BlockReactionDetailQuery(nq), nil
}

func handleGetBlockReaction(w http.ResponseWriter, r *http.Request, s *store.Store) {
	if err := requireRequestOwner(r); err != nil {
		publicError(w, err)
		return
	}
	reactionID := r.PathValue("reaction")
	if !validCanonicalNonNilUUID(reactionID) {
		publicError(w, domain.Invalid("canonical reaction UUID required"))
		return
	}
	q, err := parseBlockReactionDetailQuery(r)
	if err != nil {
		publicError(w, err)
		return
	}
	detail, err := s.GetBlockReactionPage(r.Context(), reactionID, q)
	sendJSONValue(w, detail, err)
}

func handleResolveBlockReaction(w http.ResponseWriter, r *http.Request, s *store.Store) {
	m, ok := requireOwnerNoQueryMutation(w, r)
	if !ok {
		return
	}
	reactionID := r.PathValue("reaction")
	if !validCanonicalNonNilUUID(reactionID) {
		publicError(w, domain.Invalid("canonical reaction UUID required"))
		return
	}
	var in store.ResolveBlockReactionInput
	if !decodeResultJSON(w, r, &in, []string{"action", "expected_version"}, []string{"action", "expected_version"}) {
		return
	}
	res, err := s.ResolveBlockReaction(r.Context(), reactionID, m.Key, in)
	sendStoreResult(w, res, err)
}

func parseScopedBlockEventQuery(r *http.Request, stream bool) (store.ScopedBlockReactionEventQuery, error) {
	var q store.ScopedBlockReactionEventQuery
	params, err := parseStrictQueryParams(r)
	if err != nil {
		return q, err
	}
	for name, values := range params {
		val := values[0]
		switch name {
		case "instance_id":
			if !validCanonicalNonNilUUID(val) {
				return q, domain.Invalid("canonical instance_id UUID required")
			}
			q.InstanceID = val
		case "after":
			after, err := parseCanonicalNonNegInt64(val)
			if err != nil {
				return q, err
			}
			q.After = after
		case "limit":
			if stream {
				return q, domain.Invalid("limit is unavailable on stream")
			}
			limit, err := strconv.Atoi(val)
			if err != nil || limit < 1 || limit > 500 || strconv.Itoa(limit) != val {
				return q, domain.Invalid("invalid event limit")
			}
			q.Limit = limit
		default:
			return q, domain.Invalid("unknown event query")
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

func handleScopedBlockReactionEvents(w http.ResponseWriter, r *http.Request, s *store.Store) {
	bindingID, verifier, ok := requireScopedBlockReactionAuth(w, r, s)
	if !ok {
		return
	}
	q, err := parseScopedBlockEventQuery(r, false)
	if err != nil {
		publicError(w, err)
		return
	}
	page, err := s.ScopedBlockReactionEvents(r.Context(), bindingID, verifier, q)
	sendJSONValue(w, page, err)
}

func handleScopedBlockReactionStream(serverCtx context.Context, w http.ResponseWriter, r *http.Request, s *store.Store) {
	bindingID, verifier, ok := requireScopedBlockReactionAuth(w, r, s)
	if !ok {
		return
	}
	q, err := parseScopedBlockEventQuery(r, true)
	if err != nil {
		publicError(w, err)
		return
	}
	q.Limit = 100
	page, err := s.ScopedBlockReactionEvents(r.Context(), bindingID, verifier, q)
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
			page, err = s.ScopedBlockReactionEvents(r.Context(), bindingID, verifier, q)
			if err != nil {
				return
			}
			continue
		}
		if !waitRequestStreamTick(serverCtx, r.Context(), w, rc, poll.C, heartbeat.C) {
			return
		}
		page, err = s.ScopedBlockReactionEvents(r.Context(), bindingID, verifier, q)
		if err != nil {
			return
		}
	}
}

func handleListScopedBlockReactions(w http.ResponseWriter, r *http.Request, s *store.Store) {
	bindingID, verifier, ok := requireScopedBlockReactionAuth(w, r, s)
	if !ok {
		return
	}
	q, err := parseBlockReactionListQuery(r, true)
	if err != nil {
		publicError(w, err)
		return
	}
	page, err := s.ListScopedBlockReactions(r.Context(), bindingID, verifier, q)
	sendJSONValue(w, page, err)
}

func handleGetScopedBlockReaction(w http.ResponseWriter, r *http.Request, s *store.Store) {
	bindingID, verifier, ok := requireScopedBlockReactionAuth(w, r, s)
	if !ok {
		return
	}
	reactionID := r.PathValue("reaction")
	if !validCanonicalNonNilUUID(reactionID) {
		publicError(w, domain.Invalid("canonical reaction UUID required"))
		return
	}
	q, err := parseBlockReactionDetailQuery(r)
	if err != nil {
		publicError(w, err)
		return
	}
	detail, err := s.GetScopedBlockReactionPage(r.Context(), bindingID, verifier, reactionID, q)
	sendJSONValue(w, detail, err)
}

func handleGetScopedBlockReactionContext(w http.ResponseWriter, r *http.Request, s *store.Store) {
	bindingID, verifier, ok := requireScopedBlockReactionAuth(w, r, s)
	if !ok {
		return
	}
	if r.URL.RawQuery != "" {
		publicError(w, domain.Invalid("unknown request query"))
		return
	}
	reactionID := r.PathValue("reaction")
	if !validCanonicalNonNilUUID(reactionID) {
		publicError(w, domain.Invalid("canonical reaction UUID required"))
		return
	}
	ctxData, err := s.GetScopedBlockReactionContext(r.Context(), bindingID, verifier, reactionID)
	sendJSONValue(w, ctxData, err)
}

func handleAckBlockReaction(w http.ResponseWriter, r *http.Request, s *store.Store) {
	bindingID, verifier, m, ok := requireScopedBlockReactionMutation(w, r, s)
	if !ok {
		return
	}
	reactionID := r.PathValue("reaction")
	if !validCanonicalNonNilUUID(reactionID) {
		publicError(w, domain.Invalid("canonical reaction UUID required"))
		return
	}
	var in store.AckBlockReactionInput
	if !decodeResultJSON(w, r, &in, []string{"expected_version", "handler_id"}, []string{"expected_version"}) {
		return
	}
	res, err := s.AckBlockReaction(r.Context(), bindingID, verifier, reactionID, m.Key, in)
	sendStoreResult(w, res, err)
}

func handleStartBlockReaction(w http.ResponseWriter, r *http.Request, s *store.Store) {
	bindingID, verifier, m, ok := requireScopedBlockReactionMutation(w, r, s)
	if !ok {
		return
	}
	reactionID := r.PathValue("reaction")
	if !validCanonicalNonNilUUID(reactionID) {
		publicError(w, domain.Invalid("canonical reaction UUID required"))
		return
	}
	var in store.StartBlockReactionInput
	if !decodeResultJSON(w, r, &in, []string{"expected_version", "handler_id"}, []string{"expected_version"}) {
		return
	}
	res, err := s.StartBlockReactionAnalysis(r.Context(), bindingID, verifier, reactionID, m.Key, in)
	sendStoreResult(w, res, err)
}

type blockRecommendationRequest struct {
	Classification    string                             `json:"classification"`
	CauseSummary      string                             `json:"cause_summary"`
	RecommendedAction string                             `json:"recommended_action"`
	ActionSummary     string                             `json:"action_summary"`
	Options           []domain.BlockRecommendationOption `json:"options"`
	EvidenceRefs      []string                           `json:"evidence_refs"`
}

func parseRecordBlockReactionAttemptJSON(w http.ResponseWriter, r *http.Request) (store.RecordBlockReactionAttemptInput, bool) {
	var raw struct {
		Outcome        string                      `json:"outcome"`
		Recommendation *blockRecommendationRequest `json:"recommendation"`
		FailureReason  *string                     `json:"failure_reason"`
		UnknownReason  *string                     `json:"unknown_reason"`
	}
	if !decodeResultJSON(w, r, &raw, []string{"outcome", "recommendation", "failure_reason", "unknown_reason"}, []string{"outcome"}) {
		return store.RecordBlockReactionAttemptInput{}, false
	}
	in := store.RecordBlockReactionAttemptInput{Outcome: raw.Outcome}
	switch raw.Outcome {
	case domain.BlockReactionAttemptRecommended:
		if raw.Recommendation == nil || raw.FailureReason != nil || raw.UnknownReason != nil {
			publicError(w, domain.Invalid("recommendation required and failure_reason/unknown_reason invalid for recommended outcome"))
			return store.RecordBlockReactionAttemptInput{}, false
		}
		in.Recommendation = &domain.BlockRecommendation{
			AdvisoryOnly:      true,
			Classification:    raw.Recommendation.Classification,
			CauseSummary:      raw.Recommendation.CauseSummary,
			RecommendedAction: raw.Recommendation.RecommendedAction,
			ActionSummary:     raw.Recommendation.ActionSummary,
			Options:           raw.Recommendation.Options,
			EvidenceRefs:      raw.Recommendation.EvidenceRefs,
		}
	case domain.BlockReactionAttemptRetryableFailure:
		if raw.FailureReason == nil || raw.Recommendation != nil || raw.UnknownReason != nil {
			publicError(w, domain.Invalid("failure_reason required and recommendation/unknown_reason invalid for retryable_failure"))
			return store.RecordBlockReactionAttemptInput{}, false
		}
		in.FailureReason = *raw.FailureReason
	case domain.BlockReactionAttemptUnknown:
		if raw.Recommendation != nil || raw.FailureReason != nil {
			publicError(w, domain.Invalid("recommendation and failure_reason are invalid for unknown outcome"))
			return store.RecordBlockReactionAttemptInput{}, false
		}
		if raw.UnknownReason != nil {
			if *raw.UnknownReason == "" {
				publicError(w, domain.Invalid("invalid unknown_reason"))
				return store.RecordBlockReactionAttemptInput{}, false
			}
			in.UnknownReason = *raw.UnknownReason
		}
	default:
		publicError(w, domain.Invalid("invalid attempt outcome"))
		return store.RecordBlockReactionAttemptInput{}, false
	}
	return in, true
}

func handleRecordBlockReactionAttempt(w http.ResponseWriter, r *http.Request, s *store.Store) {
	bindingID, verifier, m, ok := requireScopedBlockReactionMutation(w, r, s)
	if !ok {
		return
	}
	reactionID := r.PathValue("reaction")
	attemptID := r.PathValue("attempt")
	if !validCanonicalNonNilUUID(reactionID) || !validCanonicalNonNilUUID(attemptID) {
		publicError(w, domain.Invalid("canonical reaction and attempt UUIDs required"))
		return
	}
	in, ok := parseRecordBlockReactionAttemptJSON(w, r)
	if !ok {
		return
	}
	res, err := s.RecordBlockReactionAttempt(r.Context(), bindingID, verifier, reactionID, attemptID, m.Key, in)
	sendStoreResult(w, res, err)
}
