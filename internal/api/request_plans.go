package api

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"

	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

func mountRequestPlans(mux *http.ServeMux, s *store.Store, claimActivity *app.ACPClaimActivityTracker) {
	mux.HandleFunc("GET /acp/v1/requests/{request}/plan", func(w http.ResponseWriter, r *http.Request) {
		handleReadRequestPlan(w, r, s, claimActivity)
	})
	mux.HandleFunc("POST /acp/v1/requests/{request}/plan", func(w http.ResponseWriter, r *http.Request) {
		handleSaveRequestPlan(w, r, s, claimActivity)
	})
}

func handleReadRequestPlan(w http.ResponseWriter, r *http.Request, s *store.Store, claimActivity *app.ACPClaimActivityTracker) {
	target, _, err := requestIdentity(r, s, "plan")
	if err != nil {
		publicError(w, err)
		return
	}
	w = trackClaimActivity(w, claimActivity, target.Claim)
	version, err := parseRequestPlanQuery(r)
	if err != nil {
		publicError(w, err)
		return
	}
	view, err := s.ReadRequestPlan(r.Context(), target, version)
	if err != nil {
		publicError(w, err)
		return
	}
	data, err := json.Marshal(view)
	if err != nil {
		publicError(w, err)
		return
	}
	send(w, http.StatusOK, data)
}

func handleSaveRequestPlan(w http.ResponseWriter, r *http.Request, s *store.Store, claimActivity *app.ACPClaimActivityTracker) {
	target, _, err := requestIdentity(r, s, "save-plan")
	if err != nil {
		publicError(w, err)
		return
	}
	w = trackClaimActivity(w, claimActivity, target.Claim)
	if r.URL.RawQuery != "" {
		publicError(w, domain.Invalid("unknown request query"))
		return
	}
	m, ok := resultMutation(r)
	if !ok {
		publicError(w, domain.Invalid("canonical Idempotency-Key required"))
		return
	}
	var in store.SaveRequestPlanInput
	fields := []string{"expected_version", "text", "card_ids"}
	if !decodeResultJSON(w, r, &in, fields, fields) {
		return
	}
	res, err := s.SaveRequestPlan(r.Context(), target, m.Key, in)
	sendStoreResult(w, res, err)
}

func parseRequestPlanQuery(r *http.Request) (int64, error) {
	if r.URL.RawQuery == "" {
		return 0, nil
	}
	params, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return 0, domain.Invalid("invalid request query")
	}
	var version int64
	for name, values := range params {
		if name != "version" || len(values) != 1 {
			return 0, domain.Invalid("invalid request query")
		}
		version, err = strconv.ParseInt(values[0], 10, 64)
		if err != nil || version < 1 {
			return 0, domain.Invalid("positive plan version required")
		}
	}
	return version, nil
}
