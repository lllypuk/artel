package api

import (
	"net/http"

	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

func mountRequestExternalCompletion(mux *http.ServeMux, s *store.Store, workspaces *app.RequestWorkspaces) {
	mux.HandleFunc("PUT /acp/v1/requests/{request}/external-completion", func(w http.ResponseWriter, r *http.Request) {
		handlePutRequestExternalCompletion(w, r, s)
	})
	mux.HandleFunc("PUT /acp/v1/requests/{request}/close-external", func(w http.ResponseWriter, r *http.Request) {
		handlePutRequestCloseExternal(w, r, s, workspaces)
	})
}

func handlePutRequestCloseExternal(w http.ResponseWriter, r *http.Request, s *store.Store, workspaces *app.RequestWorkspaces) {
	m, ok := requireOwnerNoQueryMutation(w, r)
	if !ok {
		return
	}
	var in store.CloseExternalRequestInput
	allowed := []string{"reason", "revision", "block_event_id", "expected_review_id", "cancel_flow"}
	required := []string{"reason", "revision"}
	fields, ok := decodeResultJSONFields(w, r, &in, allowed, required)
	if !ok {
		return
	}
	_, hasBlockField := fields["block_event_id"]
	_, hasReviewField := fields["expected_review_id"]
	if hasBlockField == hasReviewField {
		publicError(w, domain.Invalid("specify exactly one of block_event_id or expected_review_id"))
		return
	}
	if hasBlockField && in.BlockEventID == "" {
		publicError(w, domain.Invalid("canonical block_event_id UUID required"))
		return
	}
	if hasReviewField && in.ExpectedReviewID == "" {
		publicError(w, domain.Invalid("canonical expected_review_id UUID required"))
		return
	}
	reqID := r.PathValue("request")
	policy := workspaces.ReviewPolicyForRequest(r.Context(), reqID)
	res, err := s.CloseExternalRequestWithPolicy(r.Context(), reqID, m.Key, in, policy)
	sendStoreResult(w, res, err)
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
