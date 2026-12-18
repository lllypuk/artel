package api

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

func mountEpicChannel(mux *http.ServeMux, s *store.Store) {
	mux.HandleFunc("POST /acp/v1/requests/{request}/epic-channel", func(w http.ResponseWriter, r *http.Request) {
		handlePublishEpicChannel(w, r, s)
	})
	mux.HandleFunc("GET /acp/v1/requests/{request}/epic-channel", func(w http.ResponseWriter, r *http.Request) {
		handleReadEpicChannel(w, r, s)
	})
	mux.HandleFunc("POST /acp/v1/requests/{request}/epic-channel/ack", func(w http.ResponseWriter, r *http.Request) {
		handleAckEpicChannel(w, r, s)
	})
}

func epicChannelIdentity(w http.ResponseWriter, r *http.Request, s *store.Store, action string) (store.RequestTarget, bool) {
	target, _, err := requestIdentity(r, s, action)
	if err != nil {
		publicError(w, err)
		return store.RequestTarget{}, false
	}
	if target.Actor == domain.RequestOwner {
		publicError(w, &domain.Error{Code: "forbidden", Message: "operation outside assignment"})
		return store.RequestTarget{}, false
	}
	return target, true
}

func handlePublishEpicChannel(w http.ResponseWriter, r *http.Request, s *store.Store) {
	target, ok := epicChannelIdentity(w, r, s, "epic-channel-publish")
	if !ok {
		return
	}
	if r.URL.RawQuery != "" {
		publicError(w, domain.Invalid("unknown request query"))
		return
	}
	m, ok := resultMutation(r)
	if !ok {
		publicError(w, domain.Invalid("canonical Idempotency-Key required"))
		return
	}
	var in store.PublishEpicChannelInput
	if !decodeResultJSON(w, r, &in, []string{"text"}, []string{"text"}) {
		return
	}
	res, err := s.PublishEpicChannelMessage(r.Context(), target, m.Key, in)
	sendStoreResult(w, res, err)
}

func handleReadEpicChannel(w http.ResponseWriter, r *http.Request, s *store.Store) {
	target, ok := epicChannelIdentity(w, r, s, "epic-channel-read")
	if !ok {
		return
	}
	q, err := parseEpicChannelQuery(r)
	if err != nil {
		publicError(w, err)
		return
	}
	page, err := s.ReadEpicChannel(r.Context(), target, q)
	if err != nil {
		publicError(w, err)
		return
	}
	data, err := json.Marshal(page)
	if err != nil {
		publicError(w, err)
		return
	}
	send(w, 200, data)
}

func handleAckEpicChannel(w http.ResponseWriter, r *http.Request, s *store.Store) {
	target, ok := epicChannelIdentity(w, r, s, "epic-channel-ack")
	if !ok {
		return
	}
	if r.URL.RawQuery != "" {
		publicError(w, domain.Invalid("unknown request query"))
		return
	}
	m, ok := resultMutation(r)
	if !ok {
		publicError(w, domain.Invalid("canonical Idempotency-Key required"))
		return
	}
	var in store.AckEpicChannelInput
	if !decodeResultJSON(w, r, &in, []string{"through_seq"}, []string{"through_seq"}) {
		return
	}
	res, err := s.AckEpicChannel(r.Context(), target, m.Key, in)
	sendStoreResult(w, res, err)
}

func parseEpicChannelQuery(r *http.Request) (store.EpicChannelQuery, error) {
	var q store.EpicChannelQuery
	params, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return q, domain.Invalid("invalid request query")
	}
	for name, values := range params {
		if len(values) != 1 {
			return q, domain.Invalid("invalid request query")
		}
		switch name {
		case "mode":
			mode := values[0]
			if mode != domain.EpicChannelModeUnread && mode != domain.EpicChannelModeHistory {
				return q, domain.Invalid("invalid epic channel mode")
			}
			q.Mode = mode
		case "after":
			q.After, err = strconv.ParseInt(values[0], 10, 64)
			if err != nil || q.After < 0 {
				return q, domain.Invalid("invalid request page")
			}
		case "limit":
			q.Limit, err = strconv.Atoi(values[0])
			if err != nil || q.Limit <= 0 || q.Limit > 50 {
				return q, domain.Invalid("positive page size required")
			}
		default:
			return q, domain.Invalid("unknown request query")
		}
	}
	return q, nil
}
