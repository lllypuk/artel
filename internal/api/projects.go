package api

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

const readinessCheckTimeout = 15 * time.Second

type projectListDTO struct {
	Items []app.ProjectSummary `json:"items"`
}

func mountProjects(mux *http.ServeMux, s *store.Store, readiness *app.ProjectReadiness) {
	mux.HandleFunc("GET /v1/projects", func(w http.ResponseWriter, r *http.Request) {
		handleListProjects(w, r, s)
	})
	mux.HandleFunc("GET /v1/projects/{id}/readiness", func(w http.ResponseWriter, r *http.Request) {
		handleProjectReadiness(w, r, readiness)
	})
}

func handleListProjects(w http.ResponseWriter, r *http.Request, s *store.Store) {
	if r.URL.RawQuery != "" {
		publicError(w, domain.Invalid("unknown query parameter"))
		return
	}
	projects, err := s.ListProjects(r.Context())
	if err != nil {
		publicError(w, err)
		return
	}
	items := make([]app.ProjectSummary, len(projects))
	for i, p := range projects {
		items[i] = app.SummarizeProject(p)
	}
	data, err := json.Marshal(projectListDTO{Items: items})
	if err != nil {
		publicError(w, err)
		return
	}
	send(w, http.StatusOK, data)
}

func handleProjectReadiness(w http.ResponseWriter, r *http.Request, readiness *app.ProjectReadiness) {
	if r.URL.RawQuery != "" {
		publicError(w, domain.Invalid("unknown query parameter"))
		return
	}
	projectID := r.PathValue("id")
	if !validNonNilUUID(projectID) {
		publicError(w, domain.Invalid("canonical project UUID required"))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), readinessCheckTimeout)
	defer cancel()
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(readinessCheckTimeout + 5*time.Second))

	report, err := readiness.Check(ctx, projectID)
	if err != nil {
		publicError(w, err)
		return
	}
	data, err := json.Marshal(report)
	if err != nil {
		publicError(w, err)
		return
	}
	send(w, http.StatusOK, data)
}
