package api

import (
	"bytes"
	"net/http"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

func mountRequestExternalCompletion(mux *http.ServeMux, s *store.Store) {
	mux.HandleFunc("PUT /acp/v1/requests/{request}/external-completion", func(w http.ResponseWriter, r *http.Request) {
		handlePutRequestExternalCompletion(w, r, s)
	})
	mux.HandleFunc("PUT /acp/v1/requests/{request}/close-external", func(w http.ResponseWriter, r *http.Request) {
		m, ok := requireOwnerNoQueryMutation(w, r)
		if !ok {
			return
		}
		var in store.CloseExternalRequestInput
		allowed := []string{"reason", "revision", "block_event_id", "cancel_flow"}
		required := []string{"reason", "revision", "block_event_id"}
		fields, ok := decodeResultJSONFields(w, r, &in, allowed, required)
		if !ok {
			return
		}
		if raw, present := fields["cancel_flow"]; present && bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
			publicError(w, domain.Invalid("cancel_flow must be a boolean"))
			return
		}
		res, err := s.CloseExternalRequest(r.Context(), r.PathValue("request"), m.Key, in)
		sendStoreResult(w, res, err)
	})
}

func handlePutRequestExternalCompletion(w http.ResponseWriter, r *http.Request, s *store.Store) {
	m, ok := requireOwnerNoQueryMutation(w, r)
	if !ok {
		return
	}
	reqID := r.PathValue("request")
	if !validCanonicalNonNilUUID(reqID) {
		publicError(w, domain.Invalid("canonical request UUID required"))
		return
	}
	var in store.RecordExternalCompletionInput
	if !decodeResultJSON(w, r, &in, []string{"revision", "assistance_source"}, []string{"revision"}) {
		return
	}
	res, err := s.RecordExternalCompletion(r.Context(), reqID, m.Key, in)
	sendStoreResult(w, res, err)
}
