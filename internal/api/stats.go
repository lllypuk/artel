package api

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

func mountStats(mux *http.ServeMux, s *store.Store) {
	mux.HandleFunc("GET /v1/stats/projects/{project}", func(w http.ResponseWriter, r *http.Request) {
		handleProjectStats(w, r, s)
	})
	mux.HandleFunc("GET /v1/stats/projects/{project}/flow", func(w http.ResponseWriter, r *http.Request) {
		handleProjectFlowStats(w, r, s)
	})
	mux.HandleFunc("GET /v1/stats/requests/{request}", func(w http.ResponseWriter, r *http.Request) {
		handleRequestStats(w, r, s)
	})
	mux.HandleFunc("GET /v1/stats/requests/{request}/reviews", func(w http.ResponseWriter, r *http.Request) {
		handleRequestReviewsStats(w, r, s)
	})
	mux.HandleFunc("GET /v1/stats/tasks/{card}", func(w http.ResponseWriter, r *http.Request) {
		handleTaskStats(w, r, s)
	})
	mux.HandleFunc("GET /v1/stats/agents", func(w http.ResponseWriter, r *http.Request) {
		handleAgentStats(w, r, s)
	})
}

func validNonNilUUID(id string) bool {
	u, err := uuid.Parse(id)
	return err == nil && u != uuid.Nil() && u.String() == id
}

func validStatsFilterToken(s string) bool {
	if s == "" {
		return true
	}
	if len(s) > 256 || !utf8.ValidString(s) {
		return false
	}
	for i := range len(s) {
		if s[i] < 0x20 || s[i] == 0x7f {
			return false
		}
	}
	return true
}

func parseStatsQuery(r *http.Request, allowed map[string]bool) (url.Values, error) {
	// Reject semicolon query delimiters alongside duplicate, empty, or unknown parameters.
	if strings.Contains(r.URL.RawQuery, ";") {
		return nil, domain.Invalid("invalid stats query")
	}
	params, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return nil, domain.Invalid("invalid stats query")
	}
	for name, values := range params {
		if !allowed[name] {
			return nil, domain.Invalid("unknown stats query parameter")
		}
		if len(values) != 1 || values[0] == "" {
			return nil, domain.Invalid("invalid stats query parameter")
		}
	}
	return params, nil
}

func parseStatsPeriod(params url.Values) (store.MetricsPeriod, error) {
	var period store.MetricsPeriod
	if raw := params.Get("from"); raw != "" {
		parsed, err := time.Parse(time.RFC3339Nano, raw)
		if err != nil {
			return store.MetricsPeriod{}, domain.Invalid("invalid from timestamp")
		}
		utc := parsed.UTC()
		period.From = &utc
	}
	if raw := params.Get("to"); raw != "" {
		parsed, err := time.Parse(time.RFC3339Nano, raw)
		if err != nil {
			return store.MetricsPeriod{}, domain.Invalid("invalid to timestamp")
		}
		utc := parsed.UTC()
		period.To = &utc
	}
	if period.From != nil && period.To != nil && !period.To.After(*period.From) {
		return store.MetricsPeriod{}, domain.Invalid("period end must be after start")
	}
	return period, nil
}

func handleProjectStats(w http.ResponseWriter, r *http.Request, s *store.Store) {
	projectID := r.PathValue("project")
	if !validNonNilUUID(projectID) {
		publicError(w, domain.Invalid("canonical project UUID required"))
		return
	}
	params, err := parseStatsQuery(r, map[string]bool{"from": true, "to": true})
	if err != nil {
		publicError(w, err)
		return
	}
	period, err := parseStatsPeriod(params)
	if err != nil {
		publicError(w, err)
		return
	}
	report, err := s.ProjectMetrics(r.Context(), store.ProjectMetricsQuery{
		ProjectID: projectID,
		Period:    period,
	})
	sendStats(w, report, err)
}

func handleRequestStats(w http.ResponseWriter, r *http.Request, s *store.Store) {
	requestID := r.PathValue("request")
	if !validNonNilUUID(requestID) {
		publicError(w, domain.Invalid("canonical request UUID required"))
		return
	}
	params, err := parseStatsQuery(r, map[string]bool{"from": true, "to": true})
	if err != nil {
		publicError(w, err)
		return
	}
	period, err := parseStatsPeriod(params)
	if err != nil {
		publicError(w, err)
		return
	}
	report, err := s.RequestMetrics(r.Context(), store.RequestMetricsQuery{
		RequestID: requestID,
		Period:    period,
	})
	sendStats(w, report, err)
}

func handleRequestReviewsStats(w http.ResponseWriter, r *http.Request, s *store.Store) {
	requestID := r.PathValue("request")
	if !validNonNilUUID(requestID) {
		publicError(w, domain.Invalid("canonical request UUID required"))
		return
	}
	if _, err := parseStatsQuery(r, map[string]bool{}); err != nil {
		publicError(w, err)
		return
	}
	report, err := s.RequestReviewsMetrics(r.Context(), store.RequestReviewsMetricsQuery{
		RequestID: requestID,
	})
	sendStats(w, report, err)
}

func handleTaskStats(w http.ResponseWriter, r *http.Request, s *store.Store) {
	cardID := r.PathValue("card")
	if !validNonNilUUID(cardID) {
		publicError(w, domain.Invalid("canonical card UUID required"))
		return
	}
	params, err := parseStatsQuery(r, map[string]bool{"request_id": true, "from": true, "to": true})
	if err != nil {
		publicError(w, err)
		return
	}
	requestID := params.Get("request_id")
	if requestID != "" && !validNonNilUUID(requestID) {
		publicError(w, domain.Invalid("canonical request UUID required"))
		return
	}
	period, err := parseStatsPeriod(params)
	if err != nil {
		publicError(w, err)
		return
	}
	report, err := s.CardMetrics(r.Context(), store.CardMetricsQuery{
		RequestID: requestID,
		CardID:    cardID,
		Period:    period,
	})
	sendStats(w, report, err)
}

func buildAgentStatsQuery(params url.Values) (store.AgentMetricsQuery, error) {
	q := store.AgentMetricsQuery{
		ProjectID:  params.Get("project_id"),
		RequestID:  params.Get("request_id"),
		CardID:     params.Get("card_id"),
		Role:       params.Get("role"),
		Adapter:    params.Get("adapter"),
		ProfileKey: params.Get("profile_key"),
		Model:      params.Get("model"),
	}
	for _, pair := range []struct {
		id, label string
	}{
		{q.ProjectID, "project"},
		{q.RequestID, "request"},
		{q.CardID, "card"},
	} {
		if pair.id != "" && !validNonNilUUID(pair.id) {
			return q, domain.Invalid("canonical " + pair.label + " UUID required")
		}
	}
	switch q.Role {
	case "", domain.Coordinator, "developer":
	default:
		return q, domain.Invalid("invalid agent role filter")
	}
	switch q.Adapter {
	case "", "codex", "agy", "pi", "claude", "unknown":
	default:
		return q, domain.Invalid("invalid adapter filter")
	}
	if !validStatsFilterToken(q.ProfileKey) {
		return q, domain.Invalid("invalid profile_key filter")
	}
	if !validStatsFilterToken(q.Model) {
		return q, domain.Invalid("invalid model filter")
	}
	period, err := parseStatsPeriod(params)
	if err != nil {
		return q, err
	}
	q.Period = period
	return q, nil
}

func handleAgentStats(w http.ResponseWriter, r *http.Request, s *store.Store) {
	allowed := map[string]bool{
		"project_id":  true,
		"request_id":  true,
		"card_id":     true,
		"role":        true,
		"adapter":     true,
		"profile_key": true,
		"model":       true,
		"from":        true,
		"to":          true,
	}
	params, err := parseStatsQuery(r, allowed)
	if err != nil {
		publicError(w, err)
		return
	}
	q, err := buildAgentStatsQuery(params)
	if err != nil {
		publicError(w, err)
		return
	}
	report, err := s.AgentMetrics(r.Context(), q)
	sendStats(w, report, err)
}

func sendStats(w http.ResponseWriter, report any, err error) {
	if err != nil {
		publicError(w, err)
		return
	}
	data, err := json.Marshal(report)
	if err != nil {
		publicError(w, err)
		return
	}
	if len(data) > MaxSnapshot {
		Error(w, 413, "response_too_large", "stats response exceeds limit")
		return
	}
	send(w, http.StatusOK, data)
}
