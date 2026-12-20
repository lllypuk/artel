package api

import (
	"context"
	"net/http"
	"time"

	"github.com/lllypuk/artel/internal/acp"
	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

func mountEpicGoals(
	mux *http.ServeMux,
	s *store.Store,
	workspaces *app.RequestWorkspaces,
	readiness *app.ProjectReadiness,
	probeIsolation func() error,
) {
	if probeIsolation == nil {
		probeIsolation = acp.ProbeResearchIsolation
	}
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
	mux.HandleFunc("POST "+goals+"/{goal}/research", func(w http.ResponseWriter, r *http.Request) {
		handleEnqueueEpicResearch(w, r, s, workspaces, readiness, probeIsolation)
	})
}

func handleEnqueueEpicResearch(
	w http.ResponseWriter,
	r *http.Request,
	s *store.Store,
	workspaces *app.RequestWorkspaces,
	readiness *app.ProjectReadiness,
	probeIsolation func() error,
) {
	// Authorize owner and validate idempotency key before reading any receipt.
	m, ok := requireOwnerNoQueryMutation(w, r)
	if !ok {
		return
	}
	body := struct {
		ExpectedVersion int64 `json:"expected_version"`
	}{ExpectedVersion: -1}
	if !decodeStrictDeliveryJSON(w, r, &body, []string{"expected_version"}, []string{"expected_version"}) {
		return
	}
	if body.ExpectedVersion < 0 {
		publicError(w, domain.Invalid("expected_version must be non-negative"))
		return
	}
	projectID := r.PathValue("project")
	goalID := r.PathValue("goal")

	// Exact replay returns the original committed receipt before touching Git,
	// coordinator config, or host isolation checks.
	if res, found, err := s.ReplayEpicResearchEnqueue(r.Context(), domain.RequestOwner, goalID, m.Key, projectID, body.ExpectedVersion); err != nil {
		publicError(w, err)
		return
	} else if found {
		sendStoreResult(w, res, nil)
		return
	}

	projectRoot, err := s.CheckEpicResearchTarget(r.Context(), projectID, goalID)
	if err != nil {
		publicError(w, err)
		return
	}
	mode, err := readiness.ResearchMode(projectID)
	if err != nil {
		publicError(w, err)
		return
	}
	if err := readiness.CheckResearchProjectPaths(projectRoot, ""); err != nil {
		publicError(w, err)
		return
	}
	if mode == acp.ResearchNative {
		probeIsolation = acp.ProbeResearchSupervision
	}
	if err := probeIsolation(); err != nil {
		publicError(w, domain.Conflict("research isolation is unavailable on this host; manual propose remains available"))
		return
	}
	inspectCtx, cancel := context.WithTimeout(r.Context(), app.WorkspaceTimeout)
	defer cancel()
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(app.WorkspaceTimeout + 5*time.Second))
	insp, err := workspaces.InspectProject(inspectCtx, projectRoot)
	if err != nil {
		publicError(w, app.MapWorkspaceAPIError(err))
		return
	}
	if !insp.GitRepository || !insp.HeadCommitPresent || !insp.WorktreeConstraintsOK || insp.HeadRevision == "" || insp.RepoCommonDir == "" {
		msg := "project repository is not ready for isolated research"
		if len(insp.Issues) > 0 && insp.Issues[0].Message != "" {
			msg = insp.Issues[0].Message
		}
		publicError(w, domain.Conflict(msg))
		return
	}
	binding, err := readiness.ResearchBinding(projectID, projectRoot, insp.RepoCommonDir, insp.WorktreesRoot)
	if err != nil {
		publicError(w, err)
		return
	}

	res, err := s.EnqueueEpicResearch(r.Context(), domain.RequestOwner, goalID, m.Key, store.EnqueueEpicResearchInput{
		ProjectID:       projectID,
		ExpectedVersion: body.ExpectedVersion,
		ProjectRoot:     projectRoot,
		RepoCommonDir:   insp.RepoCommonDir,
		BaseSHA:         insp.HeadRevision,
		Binding:         binding,
	})
	sendStoreResult(w, res, err)
}
