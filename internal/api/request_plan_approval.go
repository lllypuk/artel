package api

import (
	"encoding/json"
	"net/http"

	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

func mountRequestPlanApproval(mux *http.ServeMux, s *store.Store, claimActivity *app.ACPClaimActivityTracker) {
	mux.HandleFunc("GET /acp/v1/requests/{request}/proposals", func(w http.ResponseWriter, r *http.Request) {
		handleListRequestProposals(w, r, s, claimActivity)
	})
	mux.HandleFunc("POST /acp/v1/requests/{request}/plan-decision", func(w http.ResponseWriter, r *http.Request) {
		handlePostRequestPlanDecision(w, r, s)
	})
	mux.HandleFunc("POST /acp/v1/requests/{request}/research-retry", func(w http.ResponseWriter, r *http.Request) {
		handlePostRequestResearchRetry(w, r, s)
	})
	mux.HandleFunc("POST /acp/v1/requests/{request}/plan-reapproval", func(w http.ResponseWriter, r *http.Request) {
		handlePostRequestPlanReapproval(w, r, s)
	})
}

func handleListRequestProposals(w http.ResponseWriter, r *http.Request, s *store.Store, claimActivity *app.ACPClaimActivityTracker) {
	target, _, err := requestIdentity(r, s, "proposals")
	if err != nil {
		publicError(w, err)
		return
	}
	w = trackClaimActivity(w, claimActivity, target.Claim)
	if r.URL.RawQuery != "" {
		publicError(w, domain.Invalid("unknown request query"))
		return
	}
	list, err := s.ListRequestProposals(r.Context(), target)
	if err != nil {
		publicError(w, err)
		return
	}
	data, err := json.Marshal(list)
	if err != nil {
		publicError(w, err)
		return
	}
	send(w, http.StatusOK, data)
}

func handlePostRequestPlanDecision(w http.ResponseWriter, r *http.Request, s *store.Store) {
	m, ok := requireOwnerNoQueryMutation(w, r)
	if !ok {
		return
	}
	reqID := r.PathValue("request")
	if !validCanonicalNonNilUUID(reqID) {
		publicError(w, domain.Invalid("canonical request UUID required"))
		return
	}
	var in store.PlanDecisionInput
	allowed := []string{"expected_version", "decision", "note"}
	required := []string{"expected_version", "decision"}
	if !decodeResultJSON(w, r, &in, allowed, required) {
		return
	}
	res, err := s.DecideRequestPlan(r.Context(), reqID, m.Key, in)
	sendStoreResult(w, res, err)
}

func handlePostRequestResearchRetry(w http.ResponseWriter, r *http.Request, s *store.Store) {
	m, ok := requireOwnerNoQueryMutation(w, r)
	if !ok {
		return
	}
	reqID := r.PathValue("request")
	if !validCanonicalNonNilUUID(reqID) {
		publicError(w, domain.Invalid("canonical request UUID required"))
		return
	}
	var in store.RetryRequestResearchInput
	if !decodeResultJSON(w, r, &in, []string{"note"}, nil) {
		return
	}
	res, err := s.RetryRequestResearch(r.Context(), reqID, m.Key, in)
	sendStoreResult(w, res, err)
}

func handlePostRequestPlanReapproval(w http.ResponseWriter, r *http.Request, s *store.Store) {
	m, ok := requireOwnerNoQueryMutation(w, r)
	if !ok {
		return
	}
	reqID := r.PathValue("request")
	if !validCanonicalNonNilUUID(reqID) {
		publicError(w, domain.Invalid("canonical request UUID required"))
		return
	}
	var in store.ReopenPlanApprovalInput
	if !decodeResultJSON(w, r, &in, []string{"note"}, []string{"note"}) {
		return
	}
	res, err := s.ReopenRequestPlanApproval(r.Context(), reqID, m.Key, in)
	sendStoreResult(w, res, err)
}
