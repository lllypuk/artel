package api

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

const (
	readinessCheckTimeout = 15 * time.Second
	projectSmokeTimeout   = 60 * time.Second
)

type projectListDTO struct {
	Items []app.ProjectSummary `json:"items"`
}

func mountProjects(serverCtx context.Context, mux *http.ServeMux, s *store.Store, readiness *app.ProjectReadiness, attachment *app.ProjectAttachmentService, smoke *app.ProjectSmokeService, workspaces *app.RequestWorkspaces) {
	mux.HandleFunc("GET /v1/acp/profiles", func(w http.ResponseWriter, r *http.Request) {
		handleListACPProfiles(w, r, attachment)
	})
	mux.HandleFunc("GET /v1/projects", func(w http.ResponseWriter, r *http.Request) {
		handleListProjects(w, r, s)
	})
	mux.HandleFunc("GET /v1/projects/attach", func(w http.ResponseWriter, r *http.Request) {
		handleAttachmentHistory(w, r, s)
	})
	mux.HandleFunc("POST /v1/projects/attach", func(w http.ResponseWriter, r *http.Request) {
		handleAttachProject(w, r, attachment)
	})
	mux.HandleFunc("PATCH /v1/projects/{id}/binding", func(w http.ResponseWriter, r *http.Request) {
		handleUpdateProjectBinding(w, r, attachment)
	})
	mux.HandleFunc("GET /v1/projects/{id}/readiness", func(w http.ResponseWriter, r *http.Request) {
		handleProjectReadiness(w, r, readiness)
	})
	mux.HandleFunc("GET /v1/projects/{id}/preflight", func(w http.ResponseWriter, r *http.Request) {
		handleProjectPreflight(w, r, readiness)
	})
	mux.HandleFunc("POST /v1/projects/{id}/smoke", func(w http.ResponseWriter, r *http.Request) {
		handleProjectSmoke(serverCtx, w, r, smoke)
	})
	mux.HandleFunc("GET /v1/projects/{id}/worktrees/cleanup-preview", func(w http.ResponseWriter, r *http.Request) {
		handleWorktreeCleanupPreview(w, r, workspaces)
	})
	mux.HandleFunc("POST /v1/projects/{id}/worktrees/cleanup", func(w http.ResponseWriter, r *http.Request) {
		handleWorktreeCleanupExecute(serverCtx, w, r, workspaces)
	})
}

func handleListACPProfiles(w http.ResponseWriter, r *http.Request, attachment *app.ProjectAttachmentService) {
	if r.URL.RawQuery != "" {
		publicError(w, domain.Invalid("unknown query parameter"))
		return
	}
	catalog := attachment.Catalog()
	data, err := json.Marshal(catalog)
	if err != nil {
		publicError(w, err)
		return
	}
	send(w, http.StatusOK, data)
}

func validateAttachNestedProfiles(fields map[string]json.RawMessage) (map[string]bool, error) {
	versionPresent := make(map[string]bool, 5)
	for _, nestedField := range []string{"coordinator", "developer", "review", "research", "delivery_checks"} {
		raw, ok := fields[nestedField]
		if !ok {
			continue
		}
		nested, err := decodeObject(raw)
		if err != nil {
			return nil, err
		}
		if _, hasName := nested["name"]; !hasName {
			return nil, domain.Invalid("profile selection requires name")
		}
		for k := range nested {
			if k != "name" && k != "version" {
				return nil, domain.Invalid("unknown JSON field")
			}
		}
		if _, hasVer := nested["version"]; hasVer {
			versionPresent[nestedField] = true
		}
	}
	return versionPresent, nil
}

func validateExplicitAttachFields(fields map[string]json.RawMessage, versionPresent map[string]bool, out app.AttachProjectRequest) error {
	nonEmptyStrings := []struct {
		key string
		val string
	}{
		{"project_id", out.ProjectID},
		{"name", out.Name},
		{"root_path", out.RootPath},
		{"expected_head", out.ExpectedHead},
		{"expected_repo_common_dir", out.ExpectedRepoCommonDir},
		{"expected_object_format", out.ExpectedObjectFormat},
	}
	for _, item := range nonEmptyStrings {
		if _, present := fields[item.key]; present && item.val == "" {
			return domain.Invalid(item.key + " must not be empty")
		}
	}
	if _, present := fields["max_concurrent_requests"]; present && (out.MaxConcurrentRequests < 1 || out.MaxConcurrentRequests > domain.MaxProjectConcurrentRequests) {
		return domain.Invalid("max_concurrent_requests must be between 1 and 8")
	}
	if _, present := fields["expected_project_version"]; present && out.ExpectedProjectVersion <= 0 {
		return domain.Invalid("expected_project_version must be positive")
	}
	profileSelections := []struct {
		key string
		sel *app.AttachProfileSelection
	}{
		{"coordinator", &out.Coordinator},
		{"developer", &out.Developer},
		{"review", out.Review},
		{"research", out.Research},
		{"delivery_checks", out.DeliveryChecks},
	}
	for _, item := range profileSelections {
		if versionPresent[item.key] && (item.sel == nil || item.sel.Version == "") {
			return domain.Invalid(item.key + " profile version must not be empty")
		}
	}
	return nil
}

func decodeAttachProjectJSON(w http.ResponseWriter, r *http.Request) (app.AttachProjectRequest, bool) {
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxBody))
	if err != nil {
		Error(w, 413, "body_too_large", "request exceeds limit")
		return app.AttachProjectRequest{}, false
	}
	if !utf8.Valid(data) {
		publicError(w, domain.Invalid("JSON must be UTF-8"))
		return app.AttachProjectRequest{}, false
	}
	fields, err := decodeObject(data)
	if err != nil {
		publicError(w, err)
		return app.AttachProjectRequest{}, false
	}
	allowed := []string{
		"project_id",
		"name",
		"root_path",
		"description",
		"review_mode",
		"upgrade_review_mode",
		"expected_head",
		"expected_project_version",
		"expected_repo_common_dir",
		"expected_object_format",
		"coordinator",
		"developer",
		"review",
		"research",
		"delivery_checks",
		"max_concurrent_requests",
	}
	for name := range fields {
		if !slices.Contains(allowed, name) {
			publicError(w, domain.Invalid("unknown JSON field"))
			return app.AttachProjectRequest{}, false
		}
	}
	for _, reqField := range []string{"developer"} {
		if _, ok := fields[reqField]; !ok {
			publicError(w, domain.Invalid("required JSON field missing"))
			return app.AttachProjectRequest{}, false
		}
	}
	versionPresent, err := validateAttachNestedProfiles(fields)
	if err != nil {
		publicError(w, err)
		return app.AttachProjectRequest{}, false
	}
	var out app.AttachProjectRequest
	dec := json.NewDecoder(strings.NewReader(string(data)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&out); err != nil {
		publicError(w, domain.Invalid("invalid field type"))
		return app.AttachProjectRequest{}, false
	}
	if err := validateExplicitAttachFields(fields, versionPresent, out); err != nil {
		publicError(w, err)
		return app.AttachProjectRequest{}, false
	}
	return out, true
}

func handleAttachmentHistory(w http.ResponseWriter, r *http.Request, s *store.Store) {
	w.Header().Set("Cache-Control", "no-store")
	m, ok := resultMutation(r)
	if !ok || r.URL.RawQuery != "" {
		publicError(w, domain.Invalid("canonical Idempotency-Key required without query parameters"))
		return
	}
	receipt, err := s.ProjectAttachmentHistory(r.Context(), m.Key)
	if err != nil {
		publicError(w, err)
		return
	}
	data, err := json.Marshal(struct {
		RequestID string                           `json:"request_id"`
		Receipt   *domain.ProjectAttachmentReceipt `json:"receipt,omitempty"`
	}{m.Key, receipt})
	if err != nil {
		publicError(w, err)
		return
	}
	send(w, http.StatusOK, data)
}

func handleAttachProject(w http.ResponseWriter, r *http.Request, attachment *app.ProjectAttachmentService) {
	attach := attachment.Attach
	if r.URL.RawQuery == "replay_only=true" {
		attach = attachment.ReplayAttachment
	} else if r.URL.RawQuery != "" {
		publicError(w, domain.Invalid("unknown query parameter"))
		return
	}
	m, ok := resultMutation(r)
	if !ok {
		publicError(w, domain.Invalid("canonical Idempotency-Key required"))
		return
	}
	req, ok := decodeAttachProjectJSON(w, r)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), readinessCheckTimeout)
	defer cancel()
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(readinessCheckTimeout + 5*time.Second))

	res, err := attach(ctx, m.Key, r.Method, r.URL.Path, req)
	if err != nil {
		publicError(w, err)
		return
	}
	send(w, res.Status, res.Body)
}

func validateExplicitUpdateBindingFields(fields map[string]json.RawMessage, versionPresent map[string]bool, out app.UpdateProjectBindingRequest) error {
	for _, item := range []struct {
		key string
		val string
	}{
		{"expected_head", out.ExpectedHead},
		{"expected_repo_common_dir", out.ExpectedRepoCommonDir},
		{"expected_object_format", out.ExpectedObjectFormat},
	} {
		if _, present := fields[item.key]; present && item.val == "" {
			return domain.Invalid(item.key + " must not be empty")
		}
	}
	if out.ExpectedBindingVersion <= 0 {
		return domain.Invalid("expected_binding_version must be positive")
	}
	if _, present := fields["expected_project_version"]; present && out.ExpectedProjectVersion <= 0 {
		return domain.Invalid("expected_project_version must be positive")
	}
	if out.MaxConcurrentRequests != nil && (*out.MaxConcurrentRequests < 1 || *out.MaxConcurrentRequests > domain.MaxProjectConcurrentRequests) {
		return domain.Invalid("max_concurrent_requests must be between 1 and 8")
	}
	for _, item := range []struct {
		key string
		sel *app.AttachProfileSelection
	}{
		{"coordinator", out.Coordinator},
		{"developer", out.Developer},
		{"review", out.Review},
		{"research", out.Research},
		{"delivery_checks", out.DeliveryChecks},
	} {
		if versionPresent[item.key] && (item.sel == nil || item.sel.Version == "") {
			return domain.Invalid(item.key + " profile version must not be empty")
		}
	}
	return nil
}

func decodeUpdateProjectBindingJSON(w http.ResponseWriter, r *http.Request) (app.UpdateProjectBindingRequest, bool) {
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxBody))
	if err != nil {
		Error(w, 413, "body_too_large", "request exceeds limit")
		return app.UpdateProjectBindingRequest{}, false
	}
	if !utf8.Valid(data) {
		publicError(w, domain.Invalid("JSON must be UTF-8"))
		return app.UpdateProjectBindingRequest{}, false
	}
	fields, err := decodeObject(data)
	if err != nil {
		publicError(w, err)
		return app.UpdateProjectBindingRequest{}, false
	}
	allowed := []string{
		"expected_binding_version",
		"expected_project_version",
		"expected_head",
		"expected_repo_common_dir",
		"expected_object_format",
		"review_mode",
		"coordinator",
		"clear_coordinator",
		"developer",
		"review",
		"clear_review",
		"research",
		"clear_research",
		"delivery_checks",
		"clear_delivery_checks",
		"max_concurrent_requests",
	}
	for name := range fields {
		if !slices.Contains(allowed, name) {
			publicError(w, domain.Invalid("unknown JSON field"))
			return app.UpdateProjectBindingRequest{}, false
		}
	}
	if _, ok := fields["expected_binding_version"]; !ok {
		publicError(w, domain.Invalid("required JSON field missing"))
		return app.UpdateProjectBindingRequest{}, false
	}
	versionPresent, err := validateAttachNestedProfiles(fields)
	if err != nil {
		publicError(w, err)
		return app.UpdateProjectBindingRequest{}, false
	}
	var out app.UpdateProjectBindingRequest
	dec := json.NewDecoder(strings.NewReader(string(data)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&out); err != nil {
		publicError(w, domain.Invalid("invalid field type"))
		return app.UpdateProjectBindingRequest{}, false
	}
	if err := validateExplicitUpdateBindingFields(fields, versionPresent, out); err != nil {
		publicError(w, err)
		return app.UpdateProjectBindingRequest{}, false
	}
	return out, true
}

func handleUpdateProjectBinding(w http.ResponseWriter, r *http.Request, attachment *app.ProjectAttachmentService) {
	projectID := r.PathValue("id")
	if !validNonNilUUID(projectID) {
		publicError(w, domain.Invalid("canonical project UUID required"))
		return
	}
	updateFn := attachment.UpdateBinding
	if r.URL.RawQuery == "replay_only=true" {
		updateFn = attachment.ReplayUpdateBinding
	} else if r.URL.RawQuery != "" {
		publicError(w, domain.Invalid("unknown query parameter"))
		return
	}
	m, ok := resultMutation(r)
	if !ok {
		publicError(w, domain.Invalid("canonical Idempotency-Key required"))
		return
	}
	req, ok := decodeUpdateProjectBindingJSON(w, r)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), readinessCheckTimeout)
	defer cancel()
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(readinessCheckTimeout + 5*time.Second))

	res, err := updateFn(ctx, m.Key, r.Method, r.URL.Path, projectID, req)
	if err != nil {
		publicError(w, err)
		return
	}
	send(w, res.Status, res.Body)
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

func handleProjectPreflight(w http.ResponseWriter, r *http.Request, readiness *app.ProjectReadiness) {
	projectID := r.PathValue("id")
	if !validNonNilUUID(projectID) {
		publicError(w, domain.Invalid("canonical project UUID required"))
		return
	}
	var checks []string
	if r.URL.RawQuery != "" {
		params, qErr := url.ParseQuery(r.URL.RawQuery)
		if qErr != nil {
			publicError(w, domain.Invalid("invalid query parameter encoding"))
			return
		}
		for k, vals := range params {
			if k != "check" {
				publicError(w, domain.Invalid("unknown query parameter"))
				return
			}
			for _, v := range vals {
				if v == "" {
					publicError(w, domain.Invalid("non-empty check profile parameter required"))
					return
				}
				checks = append(checks, v)
			}
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), readinessCheckTimeout)
	defer cancel()
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(readinessCheckTimeout + 5*time.Second))

	report, err := readiness.Preflight(ctx, projectID, checks)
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

func handleProjectSmoke(serverCtx context.Context, w http.ResponseWriter, r *http.Request, smoke *app.ProjectSmokeService) {
	projectID := r.PathValue("id")
	if !validNonNilUUID(projectID) {
		publicError(w, domain.Invalid("canonical project UUID required"))
		return
	}
	if r.URL.RawQuery != "" {
		publicError(w, domain.Invalid("unknown query parameter"))
		return
	}
	m, ok := resultMutation(r)
	if !ok {
		publicError(w, domain.Invalid("canonical Idempotency-Key required"))
		return
	}
	var body struct {
		Role                   string `json:"role,omitempty"`
		ExpectedBindingVersion int64  `json:"expected_binding_version,omitempty"`
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxBody))
	if err != nil {
		publicError(w, &bodyLimitError{})
		return
	}
	if len(strings.TrimSpace(string(raw))) > 0 {
		fields, decErr := decodeObject(raw)
		if decErr != nil {
			publicError(w, decErr)
			return
		}
		for k := range fields {
			if k != "role" && k != "expected_binding_version" {
				publicError(w, domain.Invalid("unknown JSON field"))
				return
			}
		}
		if err := json.Unmarshal(raw, &body); err != nil {
			publicError(w, domain.Invalid("invalid JSON body"))
			return
		}
		if _, hasRole := fields["role"]; hasRole && body.Role == "" {
			publicError(w, domain.Invalid("role must be non-empty when provided"))
			return
		}
		if _, hasVer := fields["expected_binding_version"]; hasVer && body.ExpectedBindingVersion <= 0 {
			publicError(w, domain.Invalid("expected_binding_version must be a positive integer"))
			return
		}
	}
	if body.Role == "" {
		body.Role = "developer"
	}
	if body.Role != "developer" && body.Role != "coordinator" {
		publicError(w, domain.Invalid("role must be developer or coordinator"))
		return
	}
	ctx, cancel := context.WithTimeout(serverCtx, projectSmokeTimeout)
	defer cancel()
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(projectSmokeTimeout + 5*time.Second))

	res, err := smoke.RunWithExpectedBindingVersion(ctx, m.Key, projectID, body.Role, body.ExpectedBindingVersion)
	if err != nil {
		publicError(w, err)
		return
	}
	send(w, res.Status, res.Body)
}

func handleWorktreeCleanupPreview(w http.ResponseWriter, r *http.Request, workspaces *app.RequestWorkspaces) {
	projectID := r.PathValue("id")
	if !validNonNilUUID(projectID) {
		publicError(w, domain.Invalid("canonical project UUID required"))
		return
	}
	params, qErr := url.ParseQuery(r.URL.RawQuery)
	if qErr != nil {
		publicError(w, domain.Invalid("invalid query parameter encoding"))
		return
	}
	var targetBranch string
	var reqIDs []string
	for k, vals := range params {
		switch k {
		case "target_branch":
			if len(vals) != 1 || vals[0] == "" {
				publicError(w, domain.Invalid("single non-empty target_branch parameter required"))
				return
			}
			targetBranch = vals[0]
		case "request_id":
			for _, v := range vals {
				if !validNonNilUUID(v) {
					publicError(w, domain.Invalid("canonical request_id UUID required"))
					return
				}
				reqIDs = append(reqIDs, v)
			}
		default:
			publicError(w, domain.Invalid("unknown query parameter"))
			return
		}
	}
	if targetBranch == "" {
		publicError(w, domain.Invalid("target_branch query parameter required"))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), app.WorkspaceTimeout)
	defer cancel()
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(app.WorkspaceTimeout + 5*time.Second))

	preview, err := workspaces.PreviewWorktreeCleanup(ctx, projectID, targetBranch, reqIDs)
	if err != nil {
		publicError(w, err)
		return
	}
	data, err := json.Marshal(preview)
	if err != nil {
		publicError(w, err)
		return
	}
	send(w, http.StatusOK, data)
}

func handleWorktreeCleanupExecute(serverCtx context.Context, w http.ResponseWriter, r *http.Request, workspaces *app.RequestWorkspaces) {
	if r.URL.RawQuery != "" {
		publicError(w, domain.Invalid("unknown query parameter"))
		return
	}
	projectID := r.PathValue("id")
	if !validNonNilUUID(projectID) {
		publicError(w, domain.Invalid("canonical project UUID required"))
		return
	}
	m, ok := resultMutation(r)
	if !ok {
		publicError(w, domain.Invalid("canonical Idempotency-Key required"))
		return
	}
	var in domain.WorktreeCleanupExecuteInput
	allowed := []string{"target_branch", "preview_digest", "confirm", "request_ids"}
	required := []string{"target_branch", "preview_digest", "confirm"}
	if _, ok := decodeResultJSONFields(w, r, &in, allowed, required); !ok {
		return
	}
	// Once confirmed, detach cleanup execution from client disconnect so
	// state='cleaning' finishes cleanly and stores its idempotency receipt.
	ctx, cancel := context.WithTimeout(serverCtx, app.WorkspaceTimeout)
	defer cancel()
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(app.WorkspaceTimeout + 5*time.Second))

	res, err := workspaces.ExecuteWorktreeCleanup(ctx, projectID, m.Key, in)
	if err != nil {
		publicError(w, err)
		return
	}
	send(w, res.Status, res.Body)
}
