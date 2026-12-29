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

func parseOverviewInt64Cursor(raw, errMsg string) (int64, error) {
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || v < 1 || strconv.FormatInt(v, 10) != raw {
		return 0, domain.Invalid(errMsg)
	}
	return v, nil
}

func applyOverviewQueryParam(q *store.OverviewQuery, name, val string) error {
	switch name {
	case "open_limit":
		v, err := parseOverviewIntParam(val, 1, store.MaxOverviewOpenLimit, "open_limit must be between 1 and 500")
		if err != nil {
			return err
		}
		q.OpenLimit = v
	case "queue_limit":
		v, err := parseOverviewIntParam(val, 0, store.MaxOverviewQueueLimit, "queue_limit must be between 0 and 200")
		if err != nil {
			return err
		}
		q.QueueLimit = v
		q.OmitQueue = v == 0
	case "done_limit":
		v, err := parseOverviewIntParam(val, 0, store.MaxOverviewDoneLimit, "done_limit must be between 0 and 200")
		if err != nil {
			return err
		}
		q.DoneLimit = v
	case "question_limit":
		v, err := parseOverviewIntParam(val, 0, store.MaxOverviewQuestionLimit, "question_limit must be between 0 and 500")
		if err != nil {
			return err
		}
		q.QuestionLimit = v
		q.OmitQuestions = v == 0
	case "open_after":
		if !store.ValidOverviewCursor(val) {
			return domain.Invalid("invalid open_after cursor")
		}
		q.OpenAfter = val
	case "question_after":
		v, err := parseOverviewInt64Cursor(val, "invalid question_after cursor")
		if err != nil {
			return err
		}
		q.QuestionAfter = v
	case "closed":
		if val != store.ClosedFilterRecent && val != store.ClosedFilterAll {
			return domain.Invalid("closed must be recent or all")
		}
		q.Closed = val
	default:
		return domain.Invalid("unknown overview query parameter")
	}
	return nil
}

func parseOverviewQuery(r *http.Request) (store.OverviewQuery, error) {
	q := store.OverviewQuery{
		OpenLimit:     store.DefaultOverviewOpenLimit,
		QueueLimit:    store.DefaultOverviewQueueLimit,
		DoneLimit:     store.DefaultOverviewDoneLimit,
		QuestionLimit: store.DefaultOverviewQuestionLimit,
	}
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
		if err := applyOverviewQueryParam(&q, name, values[0]); err != nil {
			return q, err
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
