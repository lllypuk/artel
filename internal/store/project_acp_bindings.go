package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

func migrateProjectACPBindings(ctx context.Context, tx *sql.Tx, version int) error {
	if version < 33 {
		if _, err := tx.ExecContext(ctx, projectACPBindingsSchema); err != nil {
			return fmt.Errorf("upgrade project ACP bindings schema: %w", err)
		}
	}
	return requireSchemaQueries(ctx, tx, []string{
		"SELECT project_id,version,canonical_root,repo_common_dir,object_format,coordinator_profile,coordinator_profile_version,developer_profile,developer_profile_version,review_profile,review_profile_version,research_profile,research_profile_version,delivery_check_profile,delivery_check_profile_version,max_concurrent_requests,created_at,updated_at FROM project_acp_bindings LIMIT 0",
	}, "invalid project ACP bindings schema")
}

func optionalProfileRefColumns(ref *domain.ProfileRef) (name, version string) {
	if ref == nil {
		return "", ""
	}
	return ref.Name, ref.Version
}

func parseOptionalProfileRef(name, version string) *domain.ProfileRef {
	if name == "" && version == "" {
		return nil
	}
	return &domain.ProfileRef{Name: name, Version: version}
}

func scanProjectACPBinding(scan func(dest ...any) error) (domain.ProjectACPBinding, error) {
	var b domain.ProjectACPBinding
	var revName, revVer string
	var resName, resVer string
	var chkName, chkVer string
	err := scan(
		&b.ProjectID,
		&b.Version,
		&b.CanonicalRoot,
		&b.RepoCommonDir,
		&b.ObjectFormat,
		&b.Coordinator.Name,
		&b.Coordinator.Version,
		&b.Developer.Name,
		&b.Developer.Version,
		&revName,
		&revVer,
		&resName,
		&resVer,
		&chkName,
		&chkVer,
		&b.MaxConcurrentRequests,
		&b.CreatedAt,
		&b.UpdatedAt,
	)
	if err != nil {
		return domain.ProjectACPBinding{}, err
	}
	b.Review = parseOptionalProfileRef(revName, revVer)
	b.Research = parseOptionalProfileRef(resName, resVer)
	b.DeliveryChecks = parseOptionalProfileRef(chkName, chkVer)
	return b, nil
}

const selectProjectACPBindingColumns = `SELECT project_id,version,canonical_root,repo_common_dir,object_format,
 coordinator_profile,coordinator_profile_version,developer_profile,developer_profile_version,
 review_profile,review_profile_version,research_profile,research_profile_version,
 delivery_check_profile,delivery_check_profile_version,max_concurrent_requests,created_at,updated_at
 FROM project_acp_bindings`

func loadProjectACPBindingsTx(ctx context.Context, tx *sql.Tx) ([]domain.ProjectACPBinding, error) {
	hasBindings, err := hasTable(ctx, tx, "project_acp_bindings")
	if err != nil || !hasBindings {
		return []domain.ProjectACPBinding{}, err
	}
	rows, err := tx.QueryContext(ctx, selectProjectACPBindingColumns+" ORDER BY project_id")
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []domain.ProjectACPBinding{}
	for rows.Next() {
		b, err := scanProjectACPBinding(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

func lookupMutationReceiptTx(ctx context.Context, tx *sql.Tx, m Mutation) (Result, bool, error) {
	var method, path, hash string
	var existing Result
	err := tx.QueryRowContext(ctx, "SELECT method,path,payload_hash,status,body FROM mutation_receipts WHERE key=?", m.Key).
		Scan(&method, &path, &hash, &existing.Status, &existing.Body)
	if errors.Is(err, sql.ErrNoRows) {
		return Result{}, false, nil
	}
	if err != nil {
		return Result{}, false, err
	}
	if method != m.Method || path != m.Path || hash != m.Hash {
		return Result{}, false, domain.Conflict("idempotency key reused for a different request")
	}
	if existing.Status == 0 {
		return Result{}, false, domain.Conflict("operation with this idempotency key is already in progress")
	}
	return existing, true, nil
}

// A request latches mandatory review. An ordinary project edit cannot add a
// missing reviewer to an existing durable binding (use PATCH /v1/projects/{id}/binding
// to add the review profile and enable revmux atomically). Check only newly enabled
// projects so an old invalid binding cannot block unrelated edits or its own downgrade.
func validateReviewTransitionsTx(ctx context.Context, tx *sql.Tx, priorRevmux map[string]bool, projects []domain.Project) error {
	for _, p := range projects {
		if p.EffectiveReviewMode() != domain.ReviewModeRevmux || priorRevmux[p.ID] {
			continue
		}
		hasBindings, err := hasTable(ctx, tx, "project_acp_bindings")
		if err != nil || !hasBindings {
			return err
		}
		var missing bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM project_acp_bindings WHERE project_id=? AND review_profile='')", p.ID).Scan(&missing); err != nil {
			return err
		}
		if missing {
			return domain.Conflict("project review_mode revmux requires a review profile in the existing ACP binding")
		}
	}
	return nil
}

func validateBindableProjectTx(ctx context.Context, tx *sql.Tx, binding domain.ProjectACPBinding) error {
	var rootPath string
	var archived int
	err := tx.QueryRowContext(ctx, "SELECT root_path, archived FROM projects WHERE id=?", binding.ProjectID).Scan(&rootPath, &archived)
	if errors.Is(err, sql.ErrNoRows) {
		return &domain.Error{Code: "not_found", Message: "project not found"}
	}
	if err != nil {
		return err
	}
	if archived != 0 {
		return domain.Conflict("archived project cannot be bound")
	}
	if rootPath != binding.CanonicalRoot {
		return domain.Conflict("binding canonical root does not match registered project root")
	}
	if binding.Review == nil {
		mode, err := projectReviewModeTx(ctx, tx, binding.ProjectID)
		if err != nil {
			return err
		}
		if mode == domain.ReviewModeRevmux {
			return domain.Conflict("project review_mode revmux requires a review profile")
		}
	}
	var existingBinding int
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM project_acp_bindings WHERE project_id=?", binding.ProjectID).Scan(&existingBinding); err != nil {
		return err
	}
	if existingBinding > 0 {
		return domain.Conflict("project already has an ACP profile binding")
	}
	return nil
}

// ProjectAttachmentHistory retrieves historical defaults for the owner. This
// is never an acknowledgement of activation or a substitute for matching the
// complete mutation hash. Never return receipts from other operations.
func (s *Store) ProjectAttachmentHistory(ctx context.Context, key string) (*domain.ProjectAttachmentReceipt, error) {
	var raw []byte
	err := s.db.QueryRowContext(ctx, `SELECT body FROM mutation_receipts
		WHERE key=? AND method='POST' AND path='/v1/projects/attach' AND status=201`, key).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var receipt domain.ProjectAttachmentReceipt
	if err := json.Unmarshal(raw, &receipt); err != nil {
		return nil, err
	}
	return &receipt, nil
}

// LookupMutationReceipt checks whether m.Key already has a recorded durable
// mutation receipt. A matching (method, path, payload_hash) returns the saved
// receipt; a mismatched key reuse returns a 409 conflict error.
func (s *Store) LookupMutationReceipt(ctx context.Context, m Mutation) (Result, bool, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return Result{}, false, err
	}
	defer func() { _ = tx.Rollback() }()
	res, found, err := lookupMutationReceiptTx(ctx, tx, m)
	if err != nil {
		return Result{}, false, err
	}
	return res, found, tx.Commit()
}

// AttachProjectInput describes the validated fields persisted atomically by
// Store.AttachProject for either a newly registered project (ExistingProjectID
// empty) or an already-registered unbound project (ExistingProjectID set).
type AttachProjectInput struct {
	ExistingProjectID         string
	Name                      string
	Description               string
	ReviewMode                domain.ReviewMode
	ExpectedReviewMode        domain.ReviewMode
	UpgradeReviewMode         bool
	ExpectedProjectVersion    int64
	Binding                   domain.ProjectACPBinding
	HeadRevision              string
	AllowedDeliveryCheckNames map[string]bool
}

// UpdateProjectACPBindingInput describes the validated fields persisted
// atomically by Store.UpdateProjectACPBinding for an existing durable-bound
// project without restarting arteld.
type UpdateProjectACPBindingInput struct {
	ProjectID                 string
	ExpectedBindingVersion    int64
	ExpectedProjectVersion    int64
	ReviewMode                *domain.ReviewMode
	Binding                   domain.ProjectACPBinding
	HeadRevision              string
	AllowedDeliveryCheckNames map[string]bool
}

func insertProjectACPBindingTx(ctx context.Context, tx *sql.Tx, binding domain.ProjectACPBinding) error {
	revName, revVer := optionalProfileRefColumns(binding.Review)
	resName, resVer := optionalProfileRefColumns(binding.Research)
	chkName, chkVer := optionalProfileRefColumns(binding.DeliveryChecks)
	_, err := tx.ExecContext(ctx, `INSERT INTO project_acp_bindings(
 project_id,version,canonical_root,repo_common_dir,object_format,
 coordinator_profile,coordinator_profile_version,developer_profile,developer_profile_version,
 review_profile,review_profile_version,research_profile,research_profile_version,
 delivery_check_profile,delivery_check_profile_version,max_concurrent_requests,created_at,updated_at
) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		binding.ProjectID, binding.Version, binding.CanonicalRoot, binding.RepoCommonDir, binding.ObjectFormat,
		binding.Coordinator.Name, binding.Coordinator.Version, binding.Developer.Name, binding.Developer.Version,
		revName, revVer, resName, resVer,
		chkName, chkVer, binding.MaxConcurrentRequests, binding.CreatedAt, binding.UpdatedAt,
	)
	return err
}

func loadProjectTx(ctx context.Context, tx *sql.Tx, projectID string) (domain.Project, bool, error) {
	hasReviewMode, err := hasColumn(ctx, tx, "projects", "review_mode")
	if err != nil {
		return domain.Project{}, false, err
	}
	var data, reviewMode string
	if hasReviewMode {
		err = tx.QueryRowContext(ctx, "SELECT record, review_mode FROM projects WHERE id=?", projectID).Scan(&data, &reviewMode)
	} else {
		err = tx.QueryRowContext(ctx, "SELECT record FROM projects WHERE id=?", projectID).Scan(&data)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Project{}, false, nil
	}
	if err != nil {
		return domain.Project{}, false, err
	}
	var p domain.Project
	if err := json.Unmarshal([]byte(data), &p); err != nil {
		return domain.Project{}, false, err
	}
	if p.ReviewMode == "" {
		if reviewMode == string(domain.ReviewModeRevmux) {
			p.ReviewMode = domain.ReviewModeRevmux
		} else {
			p.ReviewMode = domain.ReviewModeCoordinator
		}
	}
	p.ReviewMode = p.EffectiveReviewMode()
	return p, true, nil
}

func ensureNoOpenAutonomousWorkTx(ctx context.Context, tx *sql.Tx, projectID string) error {
	hasMT, err := hasTable(ctx, tx, "merge_train_items")
	if err != nil {
		return err
	}
	hasResearchAttempts, err := hasTable(ctx, tx, "request_research_attempts")
	if err != nil {
		return err
	}
	hasWorkRequests, err := hasTable(ctx, tx, "work_requests")
	if err != nil {
		return err
	}
	workRequestsQuery := "SELECT count(*) FROM work_requests r WHERE r.project_id=? AND coalesce(json_extract(r.record,'$.state'),'') NOT IN ('done','closed_external','rejected')"
	acpPendingCond := "coalesce(json_extract(r.record,'$.state'),'') NOT IN ('done','closed_external','rejected') AND (a.wake > a.consumed OR a.directed != 0)"
	bgOpsQuery := "SELECT count(*) FROM background_operations WHERE project_id=? AND state IN ('queued','setup','running')"
	if hasMT {
		workRequestsQuery += " AND NOT " + legacyFrozenMergeTrainTodoSQL
		acpPendingCond = "coalesce(json_extract(r.record,'$.state'),'') NOT IN ('done','closed_external','rejected') AND NOT " + legacyFrozenMergeTrainTodoSQL + " AND (a.wake > a.consumed OR a.directed != 0)"
		if hasResearchAttempts && hasWorkRequests {
			bgOpsQuery = `SELECT count(*) FROM background_operations bo
 WHERE bo.project_id=?
  AND (
   bo.state IN ('setup','running')
   OR (
    bo.state='queued'
    AND NOT EXISTS (
     SELECT 1 FROM request_research_attempts ra
     JOIN work_requests r ON r.id=ra.request_id
     WHERE ra.operation_id=bo.id
      AND bo.kind='request_research'
      AND ` + legacyFrozenMergeTrainTodoSQL + `
    )
   )
  )`
		}
	}
	checks := []struct {
		table   string
		query   string
		message string
	}{
		{
			table:   "work_requests",
			query:   workRequestsQuery,
			message: "project has open work requests; finish or close existing autonomous queue before attaching ACP profiles",
		},
		{
			table: "acp_assignments",
			query: `SELECT count(*) FROM acp_assignments a
 JOIN work_requests r ON r.id=a.request_id
 WHERE r.project_id=?
  AND (
   a.phase IN ('setup','running')
   OR (` + acpPendingCond + `)
  )`,
			message: "project has pending or active ACP assignments; resolve existing queue before attaching ACP profiles",
		},
		{
			table:   "request_reviews",
			query:   "SELECT count(*) FROM request_reviews rv JOIN work_requests r ON r.id=rv.request_id WHERE r.project_id=? AND rv.state IN ('pending','running')",
			message: "project has pending or running reviews; resolve existing queue before attaching ACP profiles",
		},
		{
			table:   "background_operations",
			query:   bgOpsQuery,
			message: "project has queued or active background operations; resolve existing queue before modifying ACP profiles",
		},
		{
			table:   "request_acceptance_runs",
			query:   "SELECT count(*) FROM request_acceptance_runs WHERE project_id=? AND state IN ('queued','running')",
			message: "project has queued or running acceptance checks; wait for completion before modifying ACP profiles",
		},
		{
			table: "request_tech_ops",
			query: `SELECT count(*) FROM request_tech_ops t
 JOIN work_requests r ON r.id=t.request_id
 WHERE r.project_id=? AND t.status IN ('queued','running')`,
			message: "project has queued or running technical operations; wait for completion before modifying ACP profiles",
		},
		{
			table: "candidate_commit_intents",
			query: `SELECT count(*) FROM candidate_commit_intents c
 JOIN work_requests r ON r.id=c.request_id
 WHERE r.project_id=? AND c.status IN ('submitted','prepared')`,
			message: "project has pending candidate commits; wait for completion before modifying ACP profiles",
		},
		{
			table:   "project_smoke_runs",
			query:   "SELECT count(*) FROM project_smoke_runs WHERE project_id=? AND state='in_progress'",
			message: "project has an active smoke check in progress; wait for completion before modifying ACP profiles",
		},
	}
	for _, chk := range checks {
		exists, err := hasTable(ctx, tx, chk.table)
		if err != nil {
			return err
		}
		if !exists {
			continue
		}
		var count int
		if err := tx.QueryRowContext(ctx, chk.query, projectID).Scan(&count); err != nil {
			return err
		}
		if count > 0 {
			return domain.Conflict(chk.message)
		}
	}
	return nil
}

// HasOpenAutonomousWork reports whether projectID has any unfinished work
// requests, active/pending ACP assignments, pending/running reviews, or
// queued/active background operations that would block attaching ACP profiles.
func (s *Store) HasOpenAutonomousWork(ctx context.Context, projectID string) (bool, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	err = ensureNoOpenAutonomousWorkTx(ctx, tx, projectID)
	if err != nil {
		var domErr *domain.Error
		if errors.As(err, &domErr) && domErr.Code == "conflict" {
			return true, tx.Commit()
		}
		return false, err
	}
	return false, tx.Commit()
}

func createAttachedProjectTx(ctx context.Context, tx *sql.Tx, in AttachProjectInput, now string) (domain.Project, error) {
	if err := domain.ValidateText(in.Name, 1, 120); err != nil {
		return domain.Project{}, err
	}
	if !utf8.ValidString(in.Description) || len(in.Description) > 16*1024 || strings.ContainsRune(in.Description, 0) {
		return domain.Project{}, domain.Invalid("text exceeds byte limit or is not UTF-8")
	}
	reviewMode := in.ReviewMode
	if reviewMode == "" {
		reviewMode = domain.ReviewModeCoordinator
	}
	if !domain.ValidReviewMode(reviewMode) {
		return domain.Project{}, domain.Invalid("invalid project review mode")
	}
	if reviewMode == domain.ReviewModeRevmux && in.Binding.Review == nil {
		return domain.Project{}, domain.Conflict("project review_mode revmux requires a review profile")
	}
	var activeCount int
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM projects WHERE root_path=? AND archived=0", in.Binding.CanonicalRoot).Scan(&activeCount); err != nil {
		return domain.Project{}, err
	}
	if activeCount > 0 {
		return domain.Project{}, domain.Conflict("active project root already exists")
	}
	proj := domain.Project{
		ID:           uuid.NewV4().String(),
		Name:         in.Name,
		RootPath:     in.Binding.CanonicalRoot,
		Description:  in.Description,
		ReviewMode:   reviewMode,
		Version:      1,
		QueueVersion: 1,
		CreatedAt:    now,
		UpdatedAt:    now,
	}
	if err := persistProjects(ctx, tx, []domain.Project{proj}); err != nil {
		return domain.Project{}, err
	}
	if err := recordProjectCreateEventTx(ctx, tx, proj, now); err != nil {
		return domain.Project{}, err
	}
	return proj, nil
}

func recordProjectCreateEventTx(ctx context.Context, tx *sql.Tx, proj domain.Project, now string) error {
	raw, err := json.Marshal(proj)
	if err != nil {
		return err
	}
	after := map[string]any{}
	if err := json.Unmarshal(raw, &after); err != nil {
		return err
	}
	before := make(map[string]any, len(after))
	for k := range after {
		before[k] = nil
	}
	changes, err := json.Marshal([]Change{{
		Object: "project",
		ID:     proj.ID,
		Before: before,
		After:  after,
	}})
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx,
		"INSERT INTO events(action,project_id,task_id,source,timestamp,changes) VALUES(?,?,NULL,'owner_manual',?,?)",
		"project.create", proj.ID, now, string(changes))
	return err
}

func recordProjectReviewModeEditEventTx(ctx context.Context, tx *sql.Tx, before, after domain.Project, now string) error {
	changes, err := json.Marshal([]Change{{
		Object: "project",
		ID:     after.ID,
		Before: map[string]any{
			"review_mode": before.EffectiveReviewMode(),
			"version":     before.Version,
			"updated_at":  before.UpdatedAt,
		},
		After: map[string]any{
			"review_mode": after.EffectiveReviewMode(),
			"version":     after.Version,
			"updated_at":  after.UpdatedAt,
		},
	}})
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx,
		"INSERT INTO events(action,project_id,task_id,source,timestamp,changes) VALUES(?,?,NULL,'owner_manual',?,?)",
		"project.edit", after.ID, now, string(changes))
	return err
}

func checkExistingAttachReviewMode(proj domain.Project, in AttachProjectInput) (bool, error) {
	upgradeToRevmux := false
	if in.UpgradeReviewMode {
		if in.ReviewMode != domain.ReviewModeRevmux || in.ExpectedProjectVersion < 1 || in.Binding.Review == nil {
			return false, domain.Invalid("upgrade_review_mode requires review_mode=revmux, expected_project_version, and a review profile")
		}
		upgradeToRevmux = proj.EffectiveReviewMode() == domain.ReviewModeCoordinator
	} else if in.ExpectedReviewMode != "" && proj.EffectiveReviewMode() != in.ExpectedReviewMode {
		return false, domain.Conflict("requested review_mode does not match registered project review_mode")
	}
	effectiveMode := proj.EffectiveReviewMode()
	if upgradeToRevmux {
		effectiveMode = domain.ReviewModeRevmux
	}
	if effectiveMode == domain.ReviewModeRevmux && in.Binding.Review == nil {
		return false, domain.Conflict("project review_mode revmux requires a review profile")
	}
	return upgradeToRevmux, nil
}

func resolveAttachExistingProjectTx(ctx context.Context, tx *sql.Tx, in AttachProjectInput, now string) (domain.Project, error) {
	proj, found, err := loadProjectTx(ctx, tx, in.ExistingProjectID)
	if err != nil {
		return domain.Project{}, err
	}
	if !found {
		return domain.Project{}, &domain.Error{Code: "not_found", Message: "project not found"}
	}
	if proj.Archived {
		return domain.Project{}, domain.Conflict("archived project cannot be attached")
	}
	if in.ExpectedProjectVersion != 0 && in.ExpectedProjectVersion != proj.Version {
		return domain.Project{}, domain.Conflict("registered project version changed since inspection")
	}
	if proj.RootPath != in.Binding.CanonicalRoot {
		return domain.Project{}, domain.Conflict("binding canonical root does not match registered project root")
	}
	upgradeToRevmux, err := checkExistingAttachReviewMode(proj, in)
	if err != nil {
		return domain.Project{}, err
	}
	var existingBinding int
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM project_acp_bindings WHERE project_id=?", proj.ID).Scan(&existingBinding); err != nil {
		return domain.Project{}, err
	}
	if existingBinding > 0 {
		return domain.Project{}, domain.Conflict("project already has an ACP profile binding")
	}
	if err := ensureNoOpenAutonomousWorkTx(ctx, tx, proj.ID); err != nil {
		return domain.Project{}, err
	}
	if err := validateUpdateBindingAcceptanceChecks(proj.AcceptanceChecks, in.Binding, in.AllowedDeliveryCheckNames); err != nil {
		return domain.Project{}, err
	}
	if upgradeToRevmux {
		before := proj
		proj.ReviewMode = domain.ReviewModeRevmux
		proj.Version++
		proj.UpdatedAt = now
		if err := persistProjects(ctx, tx, []domain.Project{proj}); err != nil {
			return domain.Project{}, err
		}
		if err := recordProjectReviewModeEditEventTx(ctx, tx, before, proj, now); err != nil {
			return domain.Project{}, err
		}
	}
	return proj, nil
}

// AttachProject atomically records a durable project ACP binding (creating the
// project row and owner_manual audit event when ExistingProjectID is empty)
// together with its idempotency receipt in a single immediate SQLite transaction.
// When attaching to an existing project, it atomically rejects archived projects,
// existing bindings, review-mode mismatches, and any open/pending autonomous
// requests, reviews, or background operations to eliminate TOCTOU races that
// could implicitly wake an old queue.
func (s *Store) AttachProject(ctx context.Context, m Mutation, in AttachProjectInput) (Result, bool, error) {
	if !domain.ValidGitRevision(in.HeadRevision) {
		return Result{}, false, domain.Invalid("verified HEAD revision required")
	}
	binding := in.Binding
	if binding.Version == 0 {
		binding.Version = 1
	}
	if binding.MaxConcurrentRequests == 0 {
		binding.MaxConcurrentRequests = 1
	}
	if binding.Version != 1 {
		return Result{}, false, domain.Invalid("initial binding version must be 1")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Result{}, false, err
	}
	defer func() { _ = tx.Rollback() }()

	if existing, found, err := lookupMutationReceiptTx(ctx, tx, m); err != nil {
		return Result{}, false, err
	} else if found {
		return existing, true, tx.Commit()
	}

	now := time.Now().UTC().Format(time.RFC3339Nano)
	var proj domain.Project
	createdProject := false
	if in.ExistingProjectID == "" {
		proj, err = createAttachedProjectTx(ctx, tx, in, now)
		if err != nil {
			return Result{}, false, err
		}
		createdProject = true
	} else {
		proj, err = resolveAttachExistingProjectTx(ctx, tx, in, now)
		if err != nil {
			return Result{}, false, err
		}
	}

	binding.ProjectID = proj.ID
	binding.CreatedAt = now
	binding.UpdatedAt = now
	if err := domain.ValidateProjectACPBinding(binding); err != nil {
		return Result{}, false, err
	}
	if err := insertProjectACPBindingTx(ctx, tx, binding); err != nil {
		return Result{}, false, err
	}

	receipt := domain.ProjectAttachmentReceipt{
		Project:        proj,
		Binding:        binding,
		HeadRevision:   in.HeadRevision,
		CreatedProject: createdProject,
	}
	body, err := json.Marshal(receipt)
	if err != nil {
		return Result{}, false, err
	}
	res := Result{Status: http.StatusCreated, Body: body}
	if _, err := tx.ExecContext(ctx, "INSERT INTO mutation_receipts(key,method,path,payload_hash,status,body) VALUES(?,?,?,?,?,?)",
		m.Key, m.Method, m.Path, m.Hash, res.Status, res.Body); err != nil {
		return Result{}, false, err
	}
	return res, false, tx.Commit()
}

func updateProjectACPBindingRowTx(ctx context.Context, tx *sql.Tx, binding domain.ProjectACPBinding, expectedVersion int64) error {
	revName, revVer := optionalProfileRefColumns(binding.Review)
	resName, resVer := optionalProfileRefColumns(binding.Research)
	chkName, chkVer := optionalProfileRefColumns(binding.DeliveryChecks)
	execRes, err := tx.ExecContext(ctx, `UPDATE project_acp_bindings
 SET version=?,
  canonical_root=?,
  repo_common_dir=?,
  object_format=?,
  coordinator_profile=?,
  coordinator_profile_version=?,
  developer_profile=?,
  developer_profile_version=?,
  review_profile=?,
  review_profile_version=?,
  research_profile=?,
  research_profile_version=?,
  delivery_check_profile=?,
  delivery_check_profile_version=?,
  max_concurrent_requests=?,
  updated_at=?
 WHERE project_id=? AND version=?`,
		binding.Version, binding.CanonicalRoot, binding.RepoCommonDir, binding.ObjectFormat,
		binding.Coordinator.Name, binding.Coordinator.Version,
		binding.Developer.Name, binding.Developer.Version,
		revName, revVer,
		resName, resVer,
		chkName, chkVer,
		binding.MaxConcurrentRequests, binding.UpdatedAt,
		binding.ProjectID, expectedVersion,
	)
	if err != nil {
		return err
	}
	affected, err := execRes.RowsAffected()
	if err != nil {
		return err
	}
	if affected != 1 {
		return domain.Conflict("project ACP binding version changed concurrently")
	}
	return nil
}

func validateUpdateBindingAcceptanceChecks(checks []domain.AcceptanceCheckSpec, binding domain.ProjectACPBinding, allowedNames map[string]bool) error {
	if len(checks) == 0 {
		return nil
	}
	if binding.DeliveryChecks == nil {
		return domain.Conflict("cannot clear delivery_checks while project has required acceptance_checks")
	}
	for _, spec := range checks {
		if !allowedNames[spec.Profile] {
			return domain.Conflict("project acceptance_checks require delivery_checks profile " + spec.Profile)
		}
	}
	return nil
}

func loadProjectAndBindingForUpdateTx(ctx context.Context, tx *sql.Tx, in UpdateProjectACPBindingInput) (domain.Project, domain.ProjectACPBinding, error) {
	proj, found, err := loadProjectTx(ctx, tx, in.ProjectID)
	if err != nil {
		return domain.Project{}, domain.ProjectACPBinding{}, err
	}
	if !found {
		return domain.Project{}, domain.ProjectACPBinding{}, &domain.Error{Code: "not_found", Message: "project not found"}
	}
	if proj.Archived {
		return domain.Project{}, domain.ProjectACPBinding{}, domain.Conflict("archived project binding cannot be updated")
	}
	if in.ReviewMode != nil && in.ExpectedProjectVersion < 1 {
		return domain.Project{}, domain.ProjectACPBinding{}, domain.Invalid("expected_project_version is required when updating review_mode")
	}
	if in.ExpectedProjectVersion > 0 && proj.Version != in.ExpectedProjectVersion {
		return domain.Project{}, domain.ProjectACPBinding{}, domain.Conflict("registered project version changed since inspection")
	}
	if proj.RootPath != in.Binding.CanonicalRoot {
		return domain.Project{}, domain.ProjectACPBinding{}, domain.Conflict("binding canonical root does not match registered project root")
	}
	hasBindings, err := hasTable(ctx, tx, "project_acp_bindings")
	if err != nil {
		return domain.Project{}, domain.ProjectACPBinding{}, err
	}
	if !hasBindings {
		return domain.Project{}, domain.ProjectACPBinding{}, domain.Conflict("project does not have a durable ACP binding")
	}
	row := tx.QueryRowContext(ctx, selectProjectACPBindingColumns+" WHERE project_id=?", proj.ID)
	curBinding, err := scanProjectACPBinding(row.Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Project{}, domain.ProjectACPBinding{}, domain.Conflict("project does not have a durable ACP binding")
	}
	if err != nil {
		return domain.Project{}, domain.ProjectACPBinding{}, err
	}
	if curBinding.Version != in.ExpectedBindingVersion {
		return domain.Project{}, domain.ProjectACPBinding{}, domain.Conflict("project ACP binding version changed since inspection")
	}
	return proj, curBinding, nil
}

func validateUpdateProjectACPBindingInput(in UpdateProjectACPBindingInput) error {
	if !domain.ValidGitRevision(in.HeadRevision) {
		return domain.Invalid("verified HEAD revision required")
	}
	if in.ExpectedBindingVersion < 1 {
		return domain.Invalid("expected_binding_version must be positive")
	}
	if in.ReviewMode != nil && !domain.ValidReviewMode(*in.ReviewMode) {
		return domain.Invalid("invalid project review mode")
	}
	return nil
}

func applyProjectReviewModeChangeTx(ctx context.Context, tx *sql.Tx, proj domain.Project, mode *domain.ReviewMode, now string) (domain.Project, error) {
	if mode == nil || *mode == proj.EffectiveReviewMode() {
		return proj, nil
	}
	before := proj
	proj.ReviewMode = *mode
	proj.Version++
	proj.UpdatedAt = now
	if err := persistProjects(ctx, tx, []domain.Project{proj}); err != nil {
		return domain.Project{}, err
	}
	if err := recordProjectReviewModeEditEventTx(ctx, tx, before, proj, now); err != nil {
		return domain.Project{}, err
	}
	return proj, nil
}

// UpdateProjectACPBinding atomically updates a project's durable ACP binding
// (and optionally its review_mode) together with its idempotency receipt in a
// single immediate SQLite transaction. It refuses archived projects, version
// mismatches, active autonomous work, review_mode=revmux without a review
// profile, and delivery_checks incompatible with project acceptance_checks.
func (s *Store) UpdateProjectACPBinding(ctx context.Context, m Mutation, in UpdateProjectACPBindingInput) (Result, bool, error) {
	if err := validateUpdateProjectACPBindingInput(in); err != nil {
		return Result{}, false, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Result{}, false, err
	}
	defer func() { _ = tx.Rollback() }()

	if existing, found, err := lookupMutationReceiptTx(ctx, tx, m); err != nil {
		return Result{}, false, err
	} else if found {
		return existing, true, tx.Commit()
	}

	proj, curBinding, err := loadProjectAndBindingForUpdateTx(ctx, tx, in)
	if err != nil {
		return Result{}, false, err
	}
	if err := ensureNoOpenAutonomousWorkTx(ctx, tx, proj.ID); err != nil {
		return Result{}, false, err
	}
	effectiveMode := proj.EffectiveReviewMode()
	if in.ReviewMode != nil {
		effectiveMode = *in.ReviewMode
	}
	if effectiveMode == domain.ReviewModeRevmux && in.Binding.Review == nil {
		return Result{}, false, domain.Conflict("project review_mode revmux requires a review profile")
	}
	if err := validateUpdateBindingAcceptanceChecks(proj.AcceptanceChecks, in.Binding, in.AllowedDeliveryCheckNames); err != nil {
		return Result{}, false, err
	}

	now := time.Now().UTC().Format(time.RFC3339Nano)
	updated := in.Binding
	updated.ProjectID = proj.ID
	updated.Version = curBinding.Version + 1
	updated.CreatedAt = curBinding.CreatedAt
	updated.UpdatedAt = now
	if err := domain.ValidateProjectACPBinding(updated); err != nil {
		return Result{}, false, err
	}
	if err := updateProjectACPBindingRowTx(ctx, tx, updated, curBinding.Version); err != nil {
		return Result{}, false, err
	}
	proj, err = applyProjectReviewModeChangeTx(ctx, tx, proj, in.ReviewMode, now)
	if err != nil {
		return Result{}, false, err
	}

	receipt := domain.ProjectBindingUpdateReceipt{
		Project:      proj,
		Binding:      updated,
		HeadRevision: in.HeadRevision,
	}
	body, err := json.Marshal(receipt)
	if err != nil {
		return Result{}, false, err
	}
	res := Result{Status: http.StatusOK, Body: body}
	if _, err := tx.ExecContext(ctx, "INSERT INTO mutation_receipts(key,method,path,payload_hash,status,body) VALUES(?,?,?,?,?,?)",
		m.Key, m.Method, m.Path, m.Hash, res.Status, res.Body); err != nil {
		return Result{}, false, err
	}
	return res, false, tx.Commit()
}

// CreateProjectACPBinding durably stores one validated project ACP binding
// together with its idempotency receipt in a single immediate transaction.
// It refuses to overwrite an existing binding or bind an archived project.
func (s *Store) CreateProjectACPBinding(ctx context.Context, m Mutation, binding domain.ProjectACPBinding) (Result, error) {
	if binding.Version == 0 {
		binding.Version = 1
	}
	if binding.MaxConcurrentRequests == 0 {
		binding.MaxConcurrentRequests = 1
	}
	if binding.Version != 1 {
		return Result{}, domain.Invalid("initial binding version must be 1")
	}
	if err := domain.ValidateProjectACPBinding(binding); err != nil {
		return Result{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = tx.Rollback() }()

	if existing, found, err := lookupMutationReceiptTx(ctx, tx, m); err != nil {
		return Result{}, err
	} else if found {
		return existing, tx.Commit()
	}
	if err := validateBindableProjectTx(ctx, tx, binding); err != nil {
		return Result{}, err
	}

	now := time.Now().UTC().Format(time.RFC3339Nano)
	binding.CreatedAt = now
	binding.UpdatedAt = now
	if err := insertProjectACPBindingTx(ctx, tx, binding); err != nil {
		return Result{}, err
	}

	body, err := json.Marshal(binding)
	if err != nil {
		return Result{}, err
	}
	res := Result{Status: http.StatusCreated, Body: body}
	if _, err := tx.ExecContext(ctx, "INSERT INTO mutation_receipts(key,method,path,payload_hash,status,body) VALUES(?,?,?,?,?,?)",
		m.Key, m.Method, m.Path, m.Hash, res.Status, res.Body); err != nil {
		return Result{}, err
	}
	return res, tx.Commit()
}

// A stale worker snapshot must not consume queued work after a root
// edit. Call inside the same transaction that creates or claims work.
func bindingRootMismatchTx(ctx context.Context, tx *sql.Tx, id string) (bool, error) {
	present, err := hasTable(ctx, tx, "project_acp_bindings")
	if err != nil || !present {
		return false, err
	}
	var mismatch bool
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM project_acp_bindings b JOIN projects p ON p.id=b.project_id
 WHERE b.project_id=? AND p.root_path<>b.canonical_root)`, id).Scan(&mismatch)
	return mismatch, err
}

// ProjectACPBinding loads the durable ACP binding for projectID, if present.
func (s *Store) ProjectACPBinding(ctx context.Context, projectID string) (domain.ProjectACPBinding, bool, error) {
	return s.projectACPBinding(ctx, projectID, "")
}

// DispatchProjectACPBinding checks the registration and reads its optional
// binding together. A root change or archive invalidates an earlier claim,
// even when no new runtime snapshot has been published.
func (s *Store) DispatchProjectACPBinding(ctx context.Context, projectID, root string) (domain.ProjectACPBinding, bool, error) {
	if root == "" {
		return domain.ProjectACPBinding{}, false, ErrACPNoLongerReady
	}
	return s.projectACPBinding(ctx, projectID, root)
}

func (s *Store) projectACPBinding(ctx context.Context, projectID, root string) (domain.ProjectACPBinding, bool, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return domain.ProjectACPBinding{}, false, err
	}
	defer func() { _ = tx.Rollback() }()
	if root != "" {
		var active bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM projects WHERE id=? AND archived=0 AND root_path=?)", projectID, root).Scan(&active); err != nil {
			return domain.ProjectACPBinding{}, false, err
		}
		if !active {
			return domain.ProjectACPBinding{}, false, ErrACPNoLongerReady
		}
	}
	b, found, err := loadProjectACPBindingTx(ctx, tx, projectID)
	if err != nil {
		return domain.ProjectACPBinding{}, false, err
	}
	return b, found, tx.Commit()
}

func loadProjectACPBindingTx(ctx context.Context, tx *sql.Tx, projectID string) (domain.ProjectACPBinding, bool, error) {
	hasBindings, err := hasTable(ctx, tx, "project_acp_bindings")
	if err != nil || !hasBindings {
		return domain.ProjectACPBinding{}, false, err
	}
	row := tx.QueryRowContext(ctx, selectProjectACPBindingColumns+" WHERE project_id=?", projectID)
	b, err := scanProjectACPBinding(row.Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.ProjectACPBinding{}, false, nil
	}
	if err != nil {
		return domain.ProjectACPBinding{}, false, err
	}
	return b, true, nil
}

// ProjectReadinessState holds a project's policy, optional durable ACP binding,
// and required acceptance checks read from one consistent SQLite snapshot.
type ProjectReadinessState struct {
	Project          domain.Project
	HasBinding       bool
	Binding          domain.ProjectACPBinding
	AcceptanceChecks []domain.AcceptanceCheckSpec
}

// ProjectReadinessState loads project metadata/policy, optional durable ACP
// binding, and required acceptance checks in one read-only SQLite transaction.
func (s *Store) ProjectReadinessState(ctx context.Context, projectID string) (ProjectReadinessState, bool, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return ProjectReadinessState{}, false, err
	}
	defer func() { _ = tx.Rollback() }()
	proj, found, err := loadProjectTx(ctx, tx, projectID)
	if err != nil || !found {
		return ProjectReadinessState{}, false, err
	}
	binding, hasBinding, err := loadProjectACPBindingTx(ctx, tx, projectID)
	if err != nil {
		return ProjectReadinessState{}, false, err
	}
	checks, err := loadProjectAcceptanceChecksTx(ctx, tx, projectID)
	if err != nil {
		return ProjectReadinessState{}, false, err
	}
	return ProjectReadinessState{
		Project:          proj,
		HasBinding:       hasBinding,
		Binding:          binding,
		AcceptanceChecks: checks,
	}, true, tx.Commit()
}

// ListProjectACPBindings returns all stored project ACP bindings ordered by project ID.
func (s *Store) ListProjectACPBindings(ctx context.Context) ([]domain.ProjectACPBinding, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	bindings, err := loadProjectACPBindingsTx(ctx, tx)
	if err != nil {
		return nil, err
	}
	return bindings, tx.Commit()
}

// ListProjectsWithACPBindings loads all registered projects and their durable
// ACP bindings in a single consistent read-only transaction.
func (s *Store) ListProjectsWithACPBindings(ctx context.Context) ([]domain.Project, []domain.ProjectACPBinding, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = tx.Rollback() }()
	hasReviewMode, err := hasColumn(ctx, tx, "projects", "review_mode")
	if err != nil {
		return nil, nil, err
	}
	projects := []domain.Project{}
	if err := loadProjects(ctx, tx, hasReviewMode, &projects); err != nil {
		return nil, nil, err
	}
	for i := range projects {
		projects[i].ReviewMode = projects[i].EffectiveReviewMode()
	}
	bindings, err := loadProjectACPBindingsTx(ctx, tx)
	if err != nil {
		return nil, nil, err
	}
	return projects, bindings, tx.Commit()
}
