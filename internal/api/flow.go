package api

import (
	"encoding/json"
	"net/http"
	"strconv"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

const flowReportMaxBytes = 4 * 1024 * 1024

func mountFlow(mux *http.ServeMux, s *store.Store) {
	mux.HandleFunc("POST /v1/flow/{unit}/confirm", func(w http.ResponseWriter, r *http.Request) {
		handleFlowConfirm(w, r, s)
	})
	mux.HandleFunc("POST /v1/flow/{unit}/cancel", func(w http.ResponseWriter, r *http.Request) {
		handleFlowCancel(w, r, s)
	})
	mux.HandleFunc("POST /v1/flow/{unit}/checks", func(w http.ResponseWriter, r *http.Request) {
		handleFlowCheckStart(w, r, s)
	})
	mux.HandleFunc("POST /v1/flow/{unit}/checks/{check}/finish", func(w http.ResponseWriter, r *http.Request) {
		handleFlowCheckFinish(w, r, s)
	})
}

func requireFlowMutation(w http.ResponseWriter, r *http.Request) (string, string, bool) {
	if r.URL.RawQuery != "" {
		publicError(w, domain.Invalid("unknown request query"))
		return "", "", false
	}
	m, ok := resultMutation(r)
	if !ok {
		publicError(w, domain.Invalid("canonical Idempotency-Key required"))
		return "", "", false
	}
	unitID := r.PathValue("unit")
	if !validNonNilUUID(unitID) {
		publicError(w, domain.Invalid("canonical flow unit UUID required"))
		return "", "", false
	}
	return unitID, m.Key, true
}

func handleFlowConfirm(w http.ResponseWriter, r *http.Request, s *store.Store) {
	unitID, key, ok := requireFlowMutation(w, r)
	if !ok {
		return
	}
	var in store.ConfirmFlowDeliveryInput
	allowed := []string{"request_id", "revision", "delivered_at", "target_branch", "target_revision"}
	required := []string{"request_id", "revision", "delivered_at"}
	if !decodeResultJSON(w, r, &in, allowed, required) {
		return
	}
	res, err := s.ConfirmFlowDelivery(r.Context(), unitID, key, in)
	sendStoreResult(w, res, err)
}

func handleFlowCancel(w http.ResponseWriter, r *http.Request, s *store.Store) {
	unitID, key, ok := requireFlowMutation(w, r)
	if !ok {
		return
	}
	var in store.CancelFlowUnitInput
	fields := []string{"request_id", "reason"}
	if !decodeResultJSON(w, r, &in, fields, fields) {
		return
	}
	res, err := s.CancelFlowUnit(r.Context(), unitID, key, in)
	sendStoreResult(w, res, err)
}

func handleFlowCheckStart(w http.ResponseWriter, r *http.Request, s *store.Store) {
	unitID, key, ok := requireFlowMutation(w, r)
	if !ok {
		return
	}
	var in store.StartFlowCheckInput
	fields := []string{"request_id", "kind", "attempt", "base_revision", "head_revision"}
	if !decodeResultJSON(w, r, &in, fields, fields) {
		return
	}
	res, err := s.StartFlowCheck(r.Context(), unitID, key, in)
	sendStoreResult(w, res, err)
}

func handleFlowCheckFinish(w http.ResponseWriter, r *http.Request, s *store.Store) {
	unitID, key, ok := requireFlowMutation(w, r)
	if !ok {
		return
	}
	checkID := r.PathValue("check")
	if !validNonNilUUID(checkID) {
		publicError(w, domain.Invalid("canonical check UUID required"))
		return
	}
	var in store.FinishFlowCheckInput
	fields := []string{"outcome"}
	if !decodeResultJSON(w, r, &in, fields, fields) {
		return
	}
	res, err := s.FinishFlowCheck(r.Context(), unitID, checkID, key, in)
	sendStoreResult(w, res, err)
}

func handleProjectFlowStats(w http.ResponseWriter, r *http.Request, s *store.Store) {
	projectID := r.PathValue("project")
	if !validNonNilUUID(projectID) {
		publicError(w, domain.Invalid("canonical project UUID required"))
		return
	}
	allowed := map[string]bool{
		"from":     true,
		"to":       true,
		"bucket":   true,
		"list":     true,
		"unit":     true,
		"snapshot": true,
		"after":    true,
		"limit":    true,
	}
	params, err := parseStatsQuery(r, allowed)
	if err != nil {
		publicError(w, err)
		return
	}
	period, err := parseStatsPeriod(params)
	if err != nil {
		publicError(w, err)
		return
	}
	var limit int
	if rawLimit := params.Get("limit"); rawLimit != "" {
		limit, err = strconv.Atoi(rawLimit)
		if err != nil || limit < 1 || limit > store.MaxFlowPageLimit {
			publicError(w, domain.Invalid("limit must be between 1 and 100"))
			return
		}
	}
	q := store.ProjectFlowMetricsQuery{
		ProjectID:  projectID,
		From:       period.From,
		To:         period.To,
		Bucket:     params.Get("bucket"),
		List:       params.Get("list"),
		UnitID:     params.Get("unit"),
		SnapshotID: params.Get("snapshot"),
		After:      params.Get("after"),
		Limit:      limit,
	}
	report, err := s.ProjectFlowMetrics(r.Context(), q)
	if err != nil {
		publicError(w, err)
		return
	}
	data, err := json.Marshal(report)
	if err != nil {
		publicError(w, err)
		return
	}
	if len(data) > flowReportMaxBytes {
		Error(w, http.StatusRequestEntityTooLarge, "response_too_large", "flow stats response exceeds 4 MiB limit")
		return
	}
	send(w, http.StatusOK, data)
}
