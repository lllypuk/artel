package api

import (
	"net/http"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

func mountRequestExternalCompletion(mux *http.ServeMux, s *store.Store) {
	mux.HandleFunc("PUT /acp/v1/requests/{request}/external-completion", func(w http.ResponseWriter, r *http.Request) {
		handlePutRequestExternalCompletion(w, r, s)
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
