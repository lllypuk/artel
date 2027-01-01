// Package app implements the manual workflows inside store transactions.
package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"time"
	"unicode/utf8"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

const (
	CreateProject = "project.create"
	EditProject   = "project.edit"
)

// Command is a typed canonical payload; pointers distinguish omission from empty
// text. The HTTP adapter must reject unknown fields and select the action/IDs.
type Command struct {
	Action           string                        `json:"action"`
	ProjectID        string                        `json:"project_id,omitempty"`
	Name             *string                       `json:"name,omitempty"`
	RootPath         *string                       `json:"root_path,omitempty"`
	Description      *string                       `json:"description,omitempty"`
	ReviewMode       *domain.ReviewMode            `json:"review_mode,omitempty"`
	WorkspaceMode    *string                       `json:"workspace_mode,omitempty"`
	AcceptanceChecks *[]domain.AcceptanceCheckSpec `json:"acceptance_checks,omitempty"`
	Archived         *bool                         `json:"archived,omitempty"`
	ExpectedVersion  int64                         `json:"expected_version,omitempty"`
}

type Service struct {
	store               *store.Store
	runtime             *ACPRuntime
	testHookAfterCommit func(context.Context) error
}

func New(s *store.Store) *Service { return &Service{store: s} }

// NewWithRuntime constructs a manual Service that refreshes runtime after
// committed project creation and root_path or archive changes without global
// RecoverACP.
func NewWithRuntime(s *store.Store, runtime *ACPRuntime) *Service {
	return &Service{store: s, runtime: runtime}
}

func needsRuntimeRefresh(c Command) bool {
	if c.Action == CreateProject {
		return true
	}
	return c.Action == EditProject && (c.Archived != nil || c.RootPath != nil)
}

func (s *Service) refreshRuntimeAfterCommit(ctx context.Context) error {
	if s.testHookAfterCommit != nil {
		if err := s.testHookAfterCommit(ctx); err != nil {
			return err
		}
	}
	if s.runtime == nil {
		return nil
	}
	_, err := s.runtime.RefreshAfterCommit(ctx, DefaultPostCommitRefreshTimeout)
	return err
}

func (s *Service) Execute(ctx context.Context, key, method, path string, c Command) (store.Result, error) {
	id, err := uuid.Parse(key)
	if err != nil || id.String() != key {
		return store.Result{}, domain.Invalid("Idempotency-Key must be a canonical UUID")
	}
	payload, err := json.Marshal(c)
	if err != nil {
		return store.Result{}, err
	}
	hash := sha256.Sum256(payload)
	apply := func() (store.Result, error) {
		return s.store.Apply(ctx, store.Mutation{Key: key, Method: method, Path: path, Hash: hex.EncodeToString(hash[:])}, func(snap *store.Snapshot) (store.Result, *store.Event, error) {
			return execute(snap, c)
		})
	}
	var result store.Result
	var applyErr error
	if c.Action == EditProject && (c.Archived != nil || c.RootPath != nil || c.ReviewMode != nil || c.AcceptanceChecks != nil) && c.ProjectID != "" {
		if lockErr := s.store.WithDeliveryPolicyLock(ctx, c.ProjectID, func() error {
			result, applyErr = apply()
			return nil
		}); lockErr != nil {
			return store.Result{}, MapWorkspaceAPIError(lockErr)
		}
	} else {
		result, applyErr = apply()
	}
	if applyErr != nil {
		return store.Result{}, applyErr
	}
	if needsRuntimeRefresh(c) {
		if err := s.refreshRuntimeAfterCommit(ctx); err != nil {
			return store.Result{}, err
		}
	}
	return result, nil
}

func execute(snap *store.Snapshot, c Command) (store.Result, *store.Event, error) {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	event := &store.Event{Action: c.Action, ProjectID: c.ProjectID, Source: "owner_manual", Timestamp: now, Changes: []store.Change{}}
	var value any
	var err error
	status := 200
	switch c.Action {
	case CreateProject:
		value, err = createProject(snap, c, now, event)
		status = 201
	case EditProject:
		value, err = editProject(snap, c, now, event)
	default:
		err = domain.Invalid("unknown action")
	}
	if err != nil {
		return store.Result{}, nil, err
	}
	data, err := json.Marshal(value)
	if len(event.Changes) == 0 {
		event = nil
	}
	return store.Result{Status: status, Body: data}, event, err
}

func canonicalRoot(path string) (string, error) {
	if !filepath.IsAbs(path) {
		return "", domain.Invalid("root must be an absolute existing directory")
	}
	root, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", domain.Invalid("root directory unavailable")
	}
	info, err := os.Stat(root)
	if err != nil || !info.IsDir() {
		return "", domain.Invalid("root directory unavailable")
	}
	return root, nil
}

func uniqueRoot(snap *store.Snapshot, p domain.Project) error {
	for _, other := range snap.Projects {
		if other.ID != p.ID && !other.Archived && other.RootPath == p.RootPath {
			return domain.Conflict("active project root already exists")
		}
	}
	return nil
}

func validateProject(p domain.Project) error {
	if err := domain.ValidateText(p.Name, 1, 120); err != nil {
		return err
	}
	if p.ReviewMode != "" && !domain.ValidReviewMode(p.ReviewMode) {
		return domain.Invalid("invalid project review mode")
	}
	return longText(p.Description, 16*1024)
}
func longText(s string, limit int) error {
	if !utf8.ValidString(s) || len(s) > limit {
		return domain.Invalid("text exceeds byte limit or is not UTF-8")
	}
	return nil
}

func createProject(snap *store.Snapshot, c Command, now string, e *store.Event) (any, error) {
	if c.Name == nil || c.RootPath == nil {
		return nil, domain.Invalid("name and root_path are required")
	}
	root, err := canonicalRoot(*c.RootPath)
	if err != nil {
		return nil, err
	}
	p := domain.Project{ID: uuid.NewV4().String(), Name: *c.Name, RootPath: root, ReviewMode: domain.ReviewModeCoordinator, Version: 1, QueueVersion: 1, CreatedAt: now, UpdatedAt: now}
	if c.Description != nil {
		p.Description = *c.Description
	}
	if c.ReviewMode != nil {
		if !domain.ValidReviewMode(*c.ReviewMode) {
			return nil, domain.Invalid("invalid project review mode")
		}
		p.ReviewMode = *c.ReviewMode
	}
	if c.WorkspaceMode != nil {
		if !domain.ValidProjectWorkspaceMode(*c.WorkspaceMode) {
			return nil, domain.Invalid("workspace_mode must be git or none")
		}
		p.WorkspaceMode = domain.NormalizeProjectWorkspaceMode(*c.WorkspaceMode)
	}
	if p.EffectiveWorkspaceMode() == domain.ProjectWorkspaceModeNone && p.ReviewMode == domain.ReviewModeRevmux {
		return nil, domain.Invalid("revmux review mode requires a git workspace project")
	}
	if c.AcceptanceChecks != nil {
		normalized, err := domain.ValidateAcceptanceCheckSpecs(*c.AcceptanceChecks)
		if err != nil {
			return nil, err
		}
		p.AcceptanceChecks = normalized
	}
	if err := validateProject(p); err != nil {
		return nil, err
	}
	if err := uniqueRoot(snap, p); err != nil {
		return nil, err
	}
	snap.Projects = append(snap.Projects, p)
	e.ProjectID = p.ID
	addChange(e, "project", p.ID, nil, p)
	return p, nil
}

func project(snap *store.Snapshot, id string) (*domain.Project, error) {
	for i := range snap.Projects {
		if snap.Projects[i].ID == id {
			return &snap.Projects[i], nil
		}
	}
	return nil, &domain.Error{Code: "not_found", Message: "project not found"}
}

func applyProjectFields(p *domain.Project, c Command) error {
	var err error
	if c.WorkspaceMode != nil {
		if !domain.ValidProjectWorkspaceMode(*c.WorkspaceMode) {
			return domain.Invalid("workspace_mode must be git or none")
		}
		if domain.NormalizeProjectWorkspaceMode(*c.WorkspaceMode) != p.EffectiveWorkspaceMode() {
			return domain.Conflict("project workspace_mode is immutable after creation")
		}
	}
	if c.Name != nil {
		p.Name = *c.Name
	}
	if c.Description != nil {
		p.Description = *c.Description
	}
	if c.ReviewMode != nil {
		if !domain.ValidReviewMode(*c.ReviewMode) {
			return domain.Invalid("invalid project review mode")
		}
		if p.EffectiveWorkspaceMode() == domain.ProjectWorkspaceModeNone && *c.ReviewMode == domain.ReviewModeRevmux {
			return domain.Invalid("revmux review mode requires a git workspace project")
		}
		if p.EffectiveReviewMode() != *c.ReviewMode {
			p.ReviewMode = *c.ReviewMode
		}
	}
	if c.AcceptanceChecks != nil {
		normalized, err := domain.ValidateAcceptanceCheckSpecs(*c.AcceptanceChecks)
		if err != nil {
			return err
		}
		p.AcceptanceChecks = normalized
	}
	if c.RootPath != nil {
		p.RootPath, err = canonicalRoot(*c.RootPath)
		if err != nil {
			return err
		}
	}
	if c.Archived != nil {
		p.Archived = *c.Archived
	}
	return nil
}

func editProject(snap *store.Snapshot, c Command, now string, e *store.Event) (any, error) {
	p, err := project(snap, c.ProjectID)
	if err != nil {
		return nil, err
	}
	if err := domain.CheckVersion(c.ExpectedVersion, p.Version); err != nil {
		return nil, err
	}
	before := *p
	// Only an explicit unarchive may change an archived project.
	if p.Archived && (c.Archived == nil || *c.Archived || c.Name != nil || c.RootPath != nil || c.Description != nil || c.ReviewMode != nil || c.WorkspaceMode != nil || c.AcceptanceChecks != nil) {
		return nil, domain.Conflict("project is archived")
	}
	if err := applyProjectFields(p, c); err != nil {
		return nil, err
	}
	if err := validateProject(*p); err != nil {
		return nil, err
	}
	if err := checkArchive(snap, p, before.Archived); err != nil {
		return nil, err
	}
	if !reflect.DeepEqual(*p, before) {
		p.Version++
		p.UpdatedAt = now
		addChange(e, "project", p.ID, before, *p)
	}
	return *p, nil
}

func checkArchive(snap *store.Snapshot, p *domain.Project, wasArchived bool) error {
	if p.Archived {
		return nil
	}
	if wasArchived {
		root, err := canonicalRoot(p.RootPath)
		if err != nil {
			return err
		}
		p.RootPath = root
	}
	return uniqueRoot(snap, *p)
}

// Audit only changed fields (including versions), never filesystem content.
func addChange(e *store.Event, object, id string, before, after any) {
	old := fields(before)
	next := fields(after)
	b, a := map[string]any{}, map[string]any{}
	for key, v := range next {
		if !reflect.DeepEqual(old[key], v) {
			b[key] = old[key]
			a[key] = v
		}
	}
	e.Changes = append(e.Changes, store.Change{Object: object, ID: id, Before: b, After: a})
}
func fields(v any) map[string]any {
	data, _ := json.Marshal(v)
	var result map[string]any
	_ = json.Unmarshal(data, &result)
	return result
}
