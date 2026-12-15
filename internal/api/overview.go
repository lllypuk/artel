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

func parseOverviewIntParam(raw string, minVal, maxVal int, errMsg string) (int, error) {
	v, err := strconv.Atoi(raw)
	if err != nil || strconv.Itoa(v) != raw || v < minVal || v > maxVal {
		return 0, domain.Invalid(errMsg)
	}
	return v, nil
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
			v, parseErr := parseOverviewIntParam(values[0], 1, store.MaxOverviewOpenLimit, "open_limit must be between 1 and 500")
			if parseErr != nil {
				return q, parseErr
			}
			q.OpenLimit = v
		case "done_limit":
			v, parseErr := parseOverviewIntParam(values[0], 0, store.MaxOverviewDoneLimit, "done_limit must be between 0 and 200")
			if parseErr != nil {
				return q, parseErr
			}
			q.DoneLimit = v
		case "open_after":
			if !store.ValidOverviewCursor(values[0]) {
				return q, domain.Invalid("invalid open_after cursor")
			}
			q.OpenAfter = values[0]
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
