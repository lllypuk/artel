package api

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

func mountOverview(mux *http.ServeMux, s *store.Store) {
	mux.HandleFunc("GET /v1/overview", func(w http.ResponseWriter, r *http.Request) {
		handleOverview(w, r, s)
	})
}

func parseOverviewQuery(r *http.Request) (store.OverviewQuery, error) {
	var q store.OverviewQuery
	if len(r.Header.Values("X-Artel-Participant")) != 0 || len(r.Header.Values("X-Artel-Claim")) != 0 {
		return q, &domain.Error{Code: "unauthorized", Message: "owner credential required"}
	}
	if strings.Contains(r.URL.RawQuery, ";") {
		return q, domain.Invalid("invalid overview query")
	}
	params, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return q, domain.Invalid("invalid overview query")
	}
	for name, values := range params {
		if len(values) != 1 || values[0] == "" {
			return q, domain.Invalid("invalid overview query parameter")
		}
		switch name {
		case "open_limit":
			v, parseErr := strconv.Atoi(values[0])
			if parseErr != nil || strconv.Itoa(v) != values[0] || v < 1 || v > store.MaxOverviewOpenLimit {
				return q, domain.Invalid("open_limit must be between 1 and 500")
			}
			q.OpenLimit = v
		case "done_limit":
			v, parseErr := strconv.Atoi(values[0])
			if parseErr != nil || strconv.Itoa(v) != values[0] || v < 0 || v > store.MaxOverviewDoneLimit {
				return q, domain.Invalid("done_limit must be between 0 and 200")
			}
			q.DoneLimit = v
		default:
			return q, domain.Invalid("unknown overview query parameter")
		}
	}
	return q, nil
}

func handleOverview(w http.ResponseWriter, r *http.Request, s *store.Store) {
	q, err := parseOverviewQuery(r)
	if err != nil {
		publicError(w, err)
		return
	}
	report, err := s.Overview(r.Context(), q)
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
		Error(w, 413, "response_too_large", "overview response exceeds limit")
		return
	}
	send(w, http.StatusOK, data)
}
