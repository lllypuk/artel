package api

import (
	"net/http"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

func mountEpicGoals(mux *http.ServeMux, s *store.Store) {
	const goals = "/acp/v1/projects/{project}/epic-goals"
	mux.HandleFunc("GET "+goals+"/{goal}", func(w http.ResponseWriter, r *http.Request) {
		if err := requireRequestOwner(r); err != nil {
			publicError(w, err)
			return
		}
		query, err := parseStrictQueryParams(r)
		if err != nil || len(query) > 1 || (len(query) == 1 && !query.Has("after")) {
			publicError(w, domain.Invalid("invalid epic history query"))
			return
		}
		view, err := s.ReadEpicGoalPage(r.Context(), r.PathValue("project"), r.PathValue("goal"), query.Get("after"))
		sendJSONValue(w, view, err)
	})
	mux.HandleFunc("POST "+goals, func(w http.ResponseWriter, r *http.Request) {
		m, ok := requireOwnerNoQueryMutation(w, r)
		if !ok {
			return
		}
		var in store.RequestEpicGoalInput
		if !decodeStrictDeliveryJSON(w, r, &in, []string{"brief", "epic_key"}, []string{"brief"}) {
			return
		}
		in.ProjectID = r.PathValue("project")
		res, err := s.RequestEpicGoal(r.Context(), domain.RequestOwner, m.Key, in)
		sendStoreResult(w, res, err)
	})
	mux.HandleFunc("POST "+goals+"/{goal}/proposals", func(w http.ResponseWriter, r *http.Request) {
		m, ok := requireOwnerNoQueryMutation(w, r)
		if !ok {
			return
		}
		in := store.ReviseEpicGoalVersionInput{ExpectedVersion: -1}
		fields := []string{"expected_version", "goal", "boundaries", "criteria", "delivery_scope"}
		criterion := []string{"id", "description", "check", "required"}
		if !decodeStrictDeliveryJSON(w, r, &in, fields, fields,
			nestedArrayObjectSchema{field: "criteria", allowed: criterion, required: criterion},
			nestedArrayObjectSchema{field: "delivery_scope", allowed: []string{"key", "title", "summary", "criteria_ids", "depends_on"}, required: []string{"key", "title", "criteria_ids"}}) {
			return
		}
		in.ProjectID = r.PathValue("project")
		res, err := s.ReviseEpicGoalVersion(r.Context(), domain.RequestOwner, r.PathValue("goal"), m.Key, in)
		sendStoreResult(w, res, err)
	})
	mux.HandleFunc("POST "+goals+"/{goal}/decisions", func(w http.ResponseWriter, r *http.Request) {
		m, ok := requireOwnerNoQueryMutation(w, r)
		if !ok {
			return
		}
		var in store.DecideEpicGoalInput
		if !decodeStrictDeliveryJSON(w, r, &in, []string{"expected_version", "decision", "comment"}, []string{"expected_version", "decision"}) {
			return
		}
		in.ProjectID = r.PathValue("project")
		res, err := s.DecideEpicGoal(r.Context(), domain.RequestOwner, r.PathValue("goal"), m.Key, in)
		sendStoreResult(w, res, err)
	})
}
