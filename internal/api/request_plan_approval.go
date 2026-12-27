package api

import (
	"encoding/json"
	"net/http"
	"strconv"

	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

func mountRequestPlanApproval(mux *http.ServeMux, s *store.Store, workspaces *app.RequestWorkspaces, claimActivity *app.ACPClaimActivityTracker) {
	mux.HandleFunc("GET /acp/v1/requests/{request}/proposals", func(w http.ResponseWriter, r *http.Request) {
		handleListRequestProposals(w, r, s, claimActivity)
	})
	mux.HandleFunc("POST /acp/v1/requests/{request}/plan-decision", func(w http.ResponseWriter, r *http.Request) {
		handlePostRequestPlanDecision(w, r, s, workspaces)
	})
	mux.HandleFunc("POST /acp/v1/requests/{request}/research-retry", func(w http.ResponseWriter, r *http.Request) {
		handlePostRequestResearchRetry(w, r, s, workspaces)
	})
	mux.HandleFunc("POST /acp/v1/requests/{request}/plan-reapproval", func(w http.ResponseWriter, r *http.Request) {
		handlePostRequestPlanReapproval(w, r, s, workspaces)
	})
}

func parseRequestProposalsQuery(r *http.Request) (store.RequestProposalListOptions, error) {
	if r.URL.RawQuery == "" {
		return store.RequestProposalListOptions{}, nil
	}
	params, err := parseStrictQueryParams(r)
	if err != nil {
		return store.RequestProposalListOptions{}, err
	}
	var opts store.RequestProposalListOptions
	for name, values := range params {
		if len(values) != 1 {
			return store.RequestProposalListOptions{}, domain.Invalid("invalid request query")
		}
		switch name {
		case "version":
			v, parseErr := strconv.ParseInt(values[0], 10, 64)
			if parseErr != nil || v < 1 {
				return store.RequestProposalListOptions{}, domain.Invalid("positive proposal version required")
			}
			opts.Version = v
		case "latest":
			if values[0] != "true" {
				return store.RequestProposalListOptions{}, domain.Invalid("latest query parameter must be true")
			}
			opts.Latest = true
		default:
			return store.RequestProposalListOptions{}, domain.Invalid("unknown request query")
		}
	}
	if opts.Version > 0 && opts.Latest {
		return store.RequestProposalListOptions{}, domain.Invalid("cannot combine version and latest query parameters")
	}
	return opts, nil
}

func handleListRequestProposals(w http.ResponseWriter, r *http.Request, s *store.Store, claimActivity *app.ACPClaimActivityTracker) {
	target, _, err := requestIdentity(r, s, "proposals")
	if err != nil {
		publicError(w, err)
		return
	}
	w = trackClaimActivity(w, claimActivity, target.Claim)
	opts, err := parseRequestProposalsQuery(r)
	if err != nil {
		publicError(w, err)
		return
	}
	list, err := s.ListRequestProposals(r.Context(), target, opts)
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

func handlePostRequestPlanDecision(w http.ResponseWriter, r *http.Request, s *store.Store, workspaces *app.RequestWorkspaces) {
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
	allowed := []string{"expected_version", "decision", "note", "expected_status", "expected_block_id"}
	required := []string{"expected_version", "decision"}
	fields, ok := decodeResultJSONFields(w, r, &in, allowed, required)
	if !ok {
		return
	}
	if _, hasStatus := fields["expected_status"]; hasStatus && in.ExpectedStatus != domain.PlanApprovalAwaitingApproval && in.ExpectedStatus != domain.PlanApprovalResearchBlocked {
		publicError(w, domain.Invalid("expected_status must be awaiting_approval or research_blocked"))
		return
	}
	if _, hasBlockID := fields["expected_block_id"]; hasBlockID && !validCanonicalNonNilUUID(in.ExpectedBlockID) {
		publicError(w, domain.Invalid("canonical expected_block_id UUID required"))
		return
	}
	if in.Decision == domain.PlanDecisionRevise {
		if projectID, err := s.RequestProjectID(r.Context(), reqID); err == nil && !workspaces.HasActiveNativeResearch(projectID) {
			in.ResearchUnavailable = true
		}
	}
	res, err := s.DecideRequestPlan(r.Context(), reqID, m.Key, in)
	sendStoreResult(w, res, err)
}

func handlePostRequestResearchRetry(w http.ResponseWriter, r *http.Request, s *store.Store, workspaces *app.RequestWorkspaces) {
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
	fields, ok := decodeResultJSONFields(w, r, &in, []string{"note", "expected_version", "expected_block_id"}, nil)
	if !ok {
		return
	}
	if _, hasBlockID := fields["expected_block_id"]; hasBlockID && !validCanonicalNonNilUUID(in.ExpectedBlockID) {
		publicError(w, domain.Invalid("canonical expected_block_id UUID required"))
		return
	}
	if projectID, err := s.RequestProjectID(r.Context(), reqID); err == nil {
		if !workspaces.HasActiveNativeResearch(projectID) {
			in.ResearchUnavailable = true
		}
	}
	res, err := s.RetryRequestResearch(r.Context(), reqID, m.Key, in)
	sendStoreResult(w, res, err)
}

func handlePostRequestPlanReapproval(w http.ResponseWriter, r *http.Request, s *store.Store, workspaces *app.RequestWorkspaces) {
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
	if projectID, err := s.RequestProjectID(r.Context(), reqID); err == nil && !workspaces.HasActiveNativeResearch(projectID) {
		in.ResearchUnavailable = true
	}
	res, err := s.ReopenRequestPlanApproval(r.Context(), reqID, m.Key, in)
	sendStoreResult(w, res, err)
}
