package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

const maxKanbanResponseBytes = 4 * 1024 * 1024

func mountKanban(mux *http.ServeMux, s *store.Store, workspaces *app.RequestWorkspaces) {
	mux.HandleFunc("GET /v1/kanban/tasks", func(w http.ResponseWriter, r *http.Request) {
		handleKanbanTasks(w, r, s, workspaces)
	})
	mux.HandleFunc("GET /v1/kanban/requests/{id}/files", func(w http.ResponseWriter, r *http.Request) {
		handleKanbanRequestFiles(w, r, workspaces)
	})
	mux.HandleFunc("GET /v1/requests/{request}/cards/{card}/diff", func(w http.ResponseWriter, r *http.Request) {
		handleCardDiffPatch(w, r, workspaces)
	})
	mux.HandleFunc("GET /v1/requests/{seg1}/{seg2}", func(w http.ResponseWriter, r *http.Request) {
		seg1 := r.PathValue("seg1")
		seg2 := r.PathValue("seg2")
		switch {
		case seg1 == "by-number":
			handleRequestByNumber(w, r, s, seg2)
		case seg2 == "diff":
			handleRequestDiffPatch(w, r, workspaces, seg1)
		default:
			Error(w, http.StatusNotFound, "not_found", "endpoint not found")
		}
	})
}

func requireKanbanOwnerQuery(r *http.Request) (url.Values, error) {
	if len(r.Header.Values("X-Artel-Participant")) != 0 || len(r.Header.Values("X-Artel-Claim")) != 0 {
		return nil, &domain.Error{Code: "unauthorized", Message: "owner credential required"}
	}
	if strings.Contains(r.URL.RawQuery, ";") {
		return nil, domain.Invalid("invalid kanban query")
	}
	params, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return nil, domain.Invalid("invalid kanban query")
	}
	for _, values := range params {
		if len(values) != 1 || values[0] == "" {
			return nil, domain.Invalid("invalid kanban query parameter")
		}
	}
	return params, nil
}

func parseKanbanTasksQuery(r *http.Request) (store.KanbanTasksQuery, error) {
	q := store.KanbanTasksQuery{Limit: store.DefaultKanbanTasksLimit}
	params, err := requireKanbanOwnerQuery(r)
	if err != nil {
		return q, err
	}
	for name, values := range params {
		val := values[0]
		switch name {
		case "project_id":
			if !validUUID(val) {
				return q, domain.Invalid("canonical project UUID required")
			}
			q.ProjectID = val
		case "limit":
			v, err := parseOverviewIntParam(val, 1, store.MaxKanbanTasksLimit, "limit must be between 1 and 200")
			if err != nil {
				return q, err
			}
			q.Limit = v
		case "after":
			if !store.ValidKanbanTaskCursor(val) {
				return q, domain.Invalid("invalid kanban tasks cursor")
			}
			q.After = val
		case "closed":
			if val != store.ClosedFilterRecent && val != store.ClosedFilterAll {
				return q, domain.Invalid("closed must be recent or all")
			}
			q.Closed = val
		default:
			return q, domain.Invalid("unknown kanban tasks query parameter")
		}
	}
	return q, nil
}

func handleKanbanTasks(w http.ResponseWriter, r *http.Request, s *store.Store, workspaces *app.RequestWorkspaces) {
	q, err := parseKanbanTasksQuery(r)
	if err != nil {
		publicError(w, err)
		return
	}
	if workspaces != nil {
		q.ProjectReviewMaxRounds = workspaces.ProjectReviewMaxRounds()
	}
	report, err := s.KanbanTasks(r.Context(), q)
	if err != nil {
		publicError(w, err)
		return
	}
	sendKanbanResponse(w, report)
}

func handleKanbanRequestFiles(w http.ResponseWriter, r *http.Request, workspaces *app.RequestWorkspaces) {
	params, err := requireKanbanOwnerQuery(r)
	if err != nil {
		publicError(w, err)
		return
	}
	if len(params) != 0 || r.URL.RawQuery != "" {
		publicError(w, domain.Invalid("kanban request files accepts no query parameters"))
		return
	}
	reqID := r.PathValue("id")
	if !validUUID(reqID) {
		publicError(w, domain.Invalid("canonical request UUID required"))
		return
	}
	snap, err := workspaces.ObserveRequestFiles(r.Context(), reqID)
	if err != nil {
		publicError(w, err)
		return
	}
	sendKanbanResponse(w, snap)
}

func parseCanonicalShortID(raw string) (int64, bool) {
	if len(raw) == 0 || raw[0] < '1' || raw[0] > '9' {
		return 0, false
	}
	for i := 1; i < len(raw); i++ {
		if raw[i] < '0' || raw[i] > '9' {
			return 0, false
		}
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || v <= 0 {
		return 0, false
	}
	return v, true
}

func handleRequestByNumber(w http.ResponseWriter, r *http.Request, s *store.Store, rawShortID string) {
	params, err := requireKanbanOwnerQuery(r)
	if err != nil {
		publicError(w, err)
		return
	}
	if len(params) != 0 || r.URL.RawQuery != "" {
		publicError(w, domain.Invalid("request lookup by number accepts no query parameters"))
		return
	}
	shortID, ok := parseCanonicalShortID(rawShortID)
	if !ok {
		publicError(w, domain.Invalid("canonical positive integer short_id required"))
		return
	}
	lookup, err := s.LookupRequestByNumber(r.Context(), shortID)
	if err != nil {
		publicError(w, err)
		return
	}
	sendKanbanResponse(w, lookup)
}

func handleRequestDiffPatch(w http.ResponseWriter, r *http.Request, workspaces *app.RequestWorkspaces, reqID string) {
	params, err := requireKanbanOwnerQuery(r)
	if err != nil {
		publicError(w, err)
		return
	}
	scope := "local"
	for name, values := range params {
		if name != "scope" {
			publicError(w, domain.Invalid("unknown request diff query parameter"))
			return
		}
		if values[0] != "local" && values[0] != "chain" {
			publicError(w, domain.Invalid("scope must be local or chain"))
			return
		}
		scope = values[0]
	}
	if !validUUID(reqID) {
		publicError(w, domain.Invalid("canonical request UUID required"))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), app.WorkspaceTimeout)
	defer cancel()
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(app.WorkspaceTimeout + 5*time.Second))
	patch, err := workspaces.InspectRequestDiffPatch(ctx, reqID, scope)
	if err != nil {
		publicError(w, err)
		return
	}
	sendKanbanResponse(w, patch)
}

func handleCardDiffPatch(w http.ResponseWriter, r *http.Request, workspaces *app.RequestWorkspaces) {
	params, err := requireKanbanOwnerQuery(r)
	if err != nil {
		publicError(w, err)
		return
	}
	scope := "task"
	for name, values := range params {
		if name != "scope" {
			publicError(w, domain.Invalid("unknown card diff query parameter"))
			return
		}
		if values[0] != "task" && values[0] != "chain" {
			publicError(w, domain.Invalid("scope must be task or chain"))
			return
		}
		scope = values[0]
	}
	reqID := r.PathValue("request")
	cardID := r.PathValue("card")
	if !validUUID(reqID) || !validUUID(cardID) {
		publicError(w, domain.Invalid("canonical request and card UUIDs required"))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), app.WorkspaceTimeout)
	defer cancel()
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(app.WorkspaceTimeout + 5*time.Second))
	patch, err := workspaces.InspectCardDiffPatch(ctx, reqID, cardID, scope)
	if err != nil {
		publicError(w, err)
		return
	}
	sendKanbanResponse(w, patch)
}

func sendKanbanResponse(w http.ResponseWriter, v any) {
	data, err := json.Marshal(v)
	if err != nil {
		publicError(w, err)
		return
	}
	if len(data) > maxKanbanResponseBytes {
		Error(w, 413, "response_too_large", "kanban response exceeds limit")
		return
	}
	send(w, http.StatusOK, data)
}
