package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"unicode/utf8"
	"uuid"

	"golang.org/x/sys/unix"

	"github.com/lllypuk/artel/internal/acp"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/store"
	"github.com/lllypuk/artel/internal/worktree"
)

// ACPProfileCatalogResponse exposes only privacy-safe metadata for trusted
// named profiles loaded into the running arteld instance.
type ACPProfileCatalogResponse struct {
	ACPConfigLoaded       bool                                  `json:"acp_config_loaded"`
	Profiles              []acp.SafeRoleProfileSummary          `json:"profiles"`
	ReviewProfiles        []acp.SafeReviewProfileSummary        `json:"review_profiles"`
	ResearchProfiles      []acp.SafeResearchProfileSummary      `json:"research_profiles"`
	DeliveryCheckProfiles []acp.SafeDeliveryCheckProfileSummary `json:"delivery_check_profiles"`
}

// AttachProfileSelection selects one trusted named profile from the running
// daemon's catalog and optionally pins its expected canonical SHA-256 version.
type AttachProfileSelection struct {
	Name    string `json:"name"`
	Version string `json:"version,omitempty"`
}

// AttachProjectRequest is the owner-only input for unified project attachment
// (either creating and binding a new project atomically, or binding an existing
// unbound project without restarting arteld).
type AttachProjectRequest struct {
	ProjectID              string                  `json:"project_id,omitempty"`
	Name                   string                  `json:"name,omitempty"`
	RootPath               string                  `json:"root_path,omitempty"`
	Description            *string                 `json:"description,omitempty"`
	ReviewMode             *domain.ReviewMode      `json:"review_mode,omitempty"`
	UpgradeReviewMode      bool                    `json:"upgrade_review_mode,omitempty"`
	ExpectedProjectVersion int64                   `json:"expected_project_version,omitempty"`
	ExpectedHead           string                  `json:"expected_head,omitempty"`
	ExpectedRepoCommonDir  string                  `json:"expected_repo_common_dir,omitempty"`
	ExpectedObjectFormat   string                  `json:"expected_object_format,omitempty"`
	Coordinator            AttachProfileSelection  `json:"coordinator,omitzero"`
	Developer              AttachProfileSelection  `json:"developer"`
	Review                 *AttachProfileSelection `json:"review,omitempty"`
	Research               *AttachProfileSelection `json:"research,omitempty"`
	DeliveryChecks         *AttachProfileSelection `json:"delivery_checks,omitempty"`
	MaxConcurrentRequests  int                     `json:"max_concurrent_requests,omitempty"`
}

// ProjectAttachmentService coordinates non-executing pre-write verification,
// atomic SQLite persistence, and live ACPRuntime.Refresh activation for first
// and subsequent projects without restarting arteld or running RecoverACP.
type ProjectAttachmentService struct {
	store          *store.Store
	runtime        *ACPRuntime
	readiness      *ProjectReadiness
	paths          local.Paths
	instance       string
	checkAdmission func() error

	// testHookAfterCommit allows white-box tests to inject a failure or pause
	// strictly between SQLite commit and ACPRuntime.RefreshAfterCommit.
	testHookAfterCommit func(context.Context) error
	// testHookBeforeRefresh allows white-box tests to cancel caller context or
	// inspect admission strictly before ACPRuntime.RefreshAfterCommit runs on
	// both fresh commit and idempotent receipt replay paths.
	testHookBeforeRefresh func(context.Context) error
}

// NewProjectAttachmentService constructs a live project attachment service
// backed by the shared store, ACPRuntime, and read-only ProjectReadiness helper.
func NewProjectAttachmentService(
	s *store.Store,
	runtime *ACPRuntime,
	readiness *ProjectReadiness,
	paths local.Paths,
	instance string,
	checkAdmission func() error,
) *ProjectAttachmentService {
	if paths.DataDir == "" && s != nil {
		paths.DataDir = s.DataDir()
	}
	if readiness == nil && s != nil {
		if runtime != nil {
			readiness = NewProjectReadinessWithRuntime(s, paths, instance, runtime)
		} else {
			readiness = NewProjectReadiness(s, paths, instance, false, acp.Config{})
		}
	}
	return &ProjectAttachmentService{
		store:          s,
		runtime:        runtime,
		readiness:      readiness,
		paths:          paths,
		instance:       instance,
		checkAdmission: checkAdmission,
	}
}

func (svc *ProjectAttachmentService) snapshot() *ACPRuntimeSnapshot {
	if svc == nil {
		return nil
	}
	if svc.runtime != nil {
		return svc.runtime.Snapshot()
	}
	if svc.readiness != nil {
		return svc.readiness.snapshot()
	}
	return nil
}

func (svc *ProjectAttachmentService) dataDir() string {
	if svc.paths.DataDir != "" {
		return svc.paths.DataDir
	}
	if svc.store != nil {
		return svc.store.DataDir()
	}
	return ""
}

// Catalog returns a privacy-safe summary of the daemon's loaded named ACP
// profiles without revealing executable paths, arguments, private HOMEs, or secrets.
func (svc *ProjectAttachmentService) Catalog() ACPProfileCatalogResponse {
	snap := svc.snapshot()
	if snap == nil || !snap.ACPLoaded {
		empty := acp.SummarizeCatalog(acp.Config{})
		return ACPProfileCatalogResponse{
			ACPConfigLoaded:       false,
			Profiles:              empty.Profiles,
			ReviewProfiles:        empty.ReviewProfiles,
			ResearchProfiles:      empty.ResearchProfiles,
			DeliveryCheckProfiles: empty.DeliveryCheckProfiles,
		}
	}
	summary := acp.SummarizeCatalog(snap.BaseConfig)
	return ACPProfileCatalogResponse{
		ACPConfigLoaded:       true,
		Profiles:              summary.Profiles,
		ReviewProfiles:        summary.ReviewProfiles,
		ResearchProfiles:      summary.ResearchProfiles,
		DeliveryCheckProfiles: summary.DeliveryCheckProfiles,
	}
}

func (svc *ProjectAttachmentService) checkDaemonAdmission() error {
	if svc == nil || svc.checkAdmission == nil {
		return nil
	}
	if err := svc.checkAdmission(); err != nil {
		return &domain.Error{Code: "daemon_unavailable", Message: "daemon is shutting down"}
	}
	return nil
}

func (svc *ProjectAttachmentService) refreshRuntime(ctx context.Context) (*ACPRuntimeSnapshot, error) {
	if svc.runtime == nil {
		return nil, nil
	}
	if svc.testHookBeforeRefresh != nil {
		if err := svc.testHookBeforeRefresh(ctx); err != nil {
			return nil, err
		}
	}
	if err := svc.checkDaemonAdmission(); err != nil {
		return nil, err
	}
	snap, err := svc.runtime.RefreshAfterCommit(ctx, DefaultPostCommitRefreshTimeout)
	if err != nil {
		if svc.checkAdmission != nil && svc.checkAdmission() != nil {
			return nil, &domain.Error{Code: "daemon_unavailable", Message: "daemon is shutting down"}
		}
		return nil, err
	}
	return snap, nil
}

func sameOptionalProfileRef(a, b *domain.ProfileRef) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func sameProjectACPBinding(a, b domain.ProjectACPBinding) bool {
	return a.ProjectID == b.ProjectID &&
		a.Version == b.Version &&
		a.CanonicalRoot == b.CanonicalRoot &&
		a.RepoCommonDir == b.RepoCommonDir &&
		a.ObjectFormat == b.ObjectFormat &&
		a.Coordinator == b.Coordinator &&
		a.Developer == b.Developer &&
		sameOptionalProfileRef(a.Review, b.Review) &&
		sameOptionalProfileRef(a.Research, b.Research) &&
		sameOptionalProfileRef(a.DeliveryChecks, b.DeliveryChecks) &&
		a.MaxConcurrentRequests == b.MaxConcurrentRequests
}

func (svc *ProjectAttachmentService) refreshAndVerifyActiveBinding(ctx context.Context, res store.Result, replayed bool) error {
	if svc.runtime == nil {
		return nil
	}
	snap, err := svc.refreshRuntime(ctx)
	if err != nil {
		return err
	}
	var receipt domain.ProjectAttachmentReceipt
	if err := json.Unmarshal(res.Body, &receipt); err != nil {
		return &domain.Error{Code: "daemon_unavailable", Message: "attached project binding activation could not be verified"}
	}
	return verifyActiveBindingSnapshot(snap, receipt.Binding, replayed)
}

func verifyActiveBindingSnapshot(snap *ACPRuntimeSnapshot, expected domain.ProjectACPBinding, replayed bool) error {
	if snap == nil || !snap.ACPLoaded {
		return &domain.Error{Code: "daemon_unavailable", Message: "attached project binding is not active in published runtime snapshot; retry with the same Idempotency-Key"}
	}
	if _, ok := snap.Resolved.Config.Projects[expected.ProjectID]; !ok {
		return &domain.Error{Code: "daemon_unavailable", Message: "attached project binding is not active in published runtime snapshot; restore repository and retry with the same Idempotency-Key"}
	}
	activeBinding, ok := snap.Resolved.BoundProjects[expected.ProjectID]
	if !ok {
		return &domain.Error{Code: "daemon_unavailable", Message: "attached project binding is not active in published runtime snapshot; restore repository and retry with the same Idempotency-Key"}
	}
	if replayed && activeBinding.ProjectID == expected.ProjectID && activeBinding.Version > expected.Version {
		// A later live binding update already superseded this historical receipt;
		// do not fail replay demanding the older superseded version.
		return nil
	}
	if !sameProjectACPBinding(activeBinding, expected) {
		return &domain.Error{Code: "daemon_unavailable", Message: "attached project binding is not active in published runtime snapshot; restore repository and retry with the same Idempotency-Key"}
	}
	return nil
}

// Attach validates local readiness, repository identity, expected HEAD,
// protected paths, profile catalog references/versions, and mandatory review
// before atomically committing the project (when ProjectID is empty) and its
// durable ACP binding, then activating it via ACPRuntime.Refresh without
// restarting arteld or interrupting active work.
func (svc *ProjectAttachmentService) Attach(ctx context.Context, key, method, path string, req AttachProjectRequest) (store.Result, error) {
	return svc.attach(ctx, key, method, path, req, false)
}

// ReplayAttachment verifies the original request and activation but can never
// create a binding, even when the daemon changed since the owner read history.
func (svc *ProjectAttachmentService) ReplayAttachment(ctx context.Context, key, method, path string, req AttachProjectRequest) (store.Result, error) {
	return svc.attach(ctx, key, method, path, req, true)
}

func (svc *ProjectAttachmentService) attach(ctx context.Context, key, method, path string, req AttachProjectRequest, replayOnly bool) (store.Result, error) {
	if err := svc.checkDaemonAdmission(); err != nil {
		return store.Result{}, err
	}
	if !validCanonicalNonNilUUID(key) {
		return store.Result{}, domain.Invalid("Idempotency-Key must be a canonical UUID")
	}
	normalized, err := normalizeAndValidateAttachRequest(req)
	if err != nil {
		return store.Result{}, err
	}
	m, err := buildAttachMutation(key, method, path, normalized)
	if err != nil {
		return store.Result{}, err
	}

	// Check saved receipt first so lost-response retries replay cleanly and
	// still ensure ACPRuntime.Refresh activation without duplicating state.
	if existing, found, err := svc.store.LookupMutationReceipt(ctx, m); err != nil {
		return store.Result{}, err
	} else if found {
		if err := svc.refreshAndVerifyActiveBinding(ctx, existing, true); err != nil {
			return store.Result{}, err
		}
		return existing, nil
	}

	if replayOnly {
		return store.Result{}, domain.Conflict("no committed attachment for this idempotency key")
	}

	snap := svc.snapshot()
	if snap == nil || !snap.ACPLoaded {
		return store.Result{}, domain.Conflict("arteld is running without --acp-config; manual mode does not support ACP project attachment")
	}

	res, replayed, err := svc.commitAttachLocked(ctx, snap, m, normalized)
	if err != nil {
		return store.Result{}, err
	}
	if !replayed && svc.testHookAfterCommit != nil {
		if err := svc.testHookAfterCommit(ctx); err != nil {
			return store.Result{}, err
		}
	}
	if err := svc.refreshAndVerifyActiveBinding(ctx, res, replayed); err != nil {
		return store.Result{}, err
	}
	return res, nil
}

func (svc *ProjectAttachmentService) commitAttachLocked(
	ctx context.Context,
	snap *ACPRuntimeSnapshot,
	m store.Mutation,
	normalized AttachProjectRequest,
) (res store.Result, replayed bool, err error) {
	runAttach := func() error {
		if existing, found, recErr := svc.store.LookupMutationReceipt(ctx, m); recErr != nil {
			return recErr
		} else if found {
			res = existing
			replayed = true
			return nil
		}
		attachInput, prepErr := svc.prepareAndVerifyAttach(ctx, snap, normalized)
		if prepErr != nil {
			return prepErr
		}
		if admErr := svc.checkDaemonAdmission(); admErr != nil {
			return admErr
		}
		var storeErr error
		res, replayed, storeErr = svc.store.AttachProject(ctx, m, attachInput)
		return storeErr
	}
	if normalized.ProjectID != "" {
		if lockErr := svc.store.WithDeliveryPolicyLock(ctx, normalized.ProjectID, runAttach); lockErr != nil {
			return store.Result{}, false, MapWorkspaceAPIError(lockErr)
		}
		return res, replayed, nil
	}
	if err := runAttach(); err != nil {
		return store.Result{}, false, err
	}
	return res, replayed, nil
}

func (svc *ProjectAttachmentService) prepareAndVerifyAttach(
	ctx context.Context,
	snap *ACPRuntimeSnapshot,
	normalized AttachProjectRequest,
) (store.AttachProjectInput, error) {
	canonicalRoot, effectiveReviewMode, err := svc.resolveAttachTarget(ctx, snap, normalized)
	if err != nil {
		return store.AttachProjectInput{}, err
	}
	binding, err := resolveAttachProfileBindings(snap.BaseConfig, normalized, effectiveReviewMode, canonicalRoot)
	if err != nil {
		return store.AttachProjectInput{}, err
	}
	wsInspect, err := svc.verifyAttachWorkspace(ctx, snap, canonicalRoot, normalized)
	if err != nil {
		return store.AttachProjectInput{}, err
	}
	binding.RepoCommonDir = wsInspect.RepoCommonDir
	binding.ObjectFormat = wsInspect.ObjectFormat

	candidateProj, issues := acp.ValidateCandidateBinding(snap.BaseConfig, snap.Resolved.Config.Projects, binding)
	if len(issues) > 0 {
		return store.AttachProjectInput{}, domain.Conflict(issues[0].Message)
	}
	if err := svc.verifyAttachLocalReadiness(ctx, snap, effectiveReviewMode, candidateProj, canonicalRoot, wsInspect); err != nil {
		return store.AttachProjectInput{}, err
	}
	allowedCheckNames := deliveryCheckNameSet(candidateProj.DeliveryChecks)
	if normalized.ProjectID != "" {
		if proj, found, pErr := svc.store.Project(ctx, normalized.ProjectID); pErr != nil {
			return store.AttachProjectInput{}, pErr
		} else if found {
			if err := checkAcceptanceChecksAgainstVerifier(proj.AcceptanceChecks, candidateProj.DeliveryChecks, allowedCheckNames); err != nil {
				return store.AttachProjectInput{}, err
			}
		}
	}
	return buildStoreAttachInput(normalized, effectiveReviewMode, binding, wsInspect.HeadRevision, allowedCheckNames), nil
}

func validCanonicalNonNilUUID(s string) bool {
	u, err := uuid.Parse(s)
	return err == nil && u != (uuid.UUID{}) && u.String() == s
}

func validCleanAbsolutePathArg(p string) bool {
	if p == "" || p == "/" || !utf8.ValidString(p) || strings.ContainsRune(p, 0) {
		return false
	}
	return filepath.IsAbs(p) && filepath.Clean(p) == p
}

func validateProfileSelection(sel AttachProfileSelection, role string) error {
	if !domain.ValidProfileName(sel.Name) {
		return domain.Invalid("invalid " + role + " profile name")
	}
	if sel.Version != "" && !domain.ValidProfileVersion(sel.Version) {
		return domain.Invalid("invalid " + role + " profile version")
	}
	return nil
}

func validateOptionalProfileSelection(sel *AttachProfileSelection, role string) error {
	if sel == nil {
		return nil
	}
	return validateProfileSelection(*sel, role)
}

func normalizeAndValidateAttachRequest(req AttachProjectRequest) (AttachProjectRequest, error) {
	if err := validateAttachTargetRequest(req); err != nil {
		return AttachProjectRequest{}, err
	}
	if err := validateAttachExpectationRequest(req); err != nil {
		return AttachProjectRequest{}, err
	}
	if err := validateAttachProfileSelections(req); err != nil {
		return AttachProjectRequest{}, err
	}
	if req.MaxConcurrentRequests == 0 {
		req.MaxConcurrentRequests = 1
	}
	if req.MaxConcurrentRequests < 1 || req.MaxConcurrentRequests > domain.MaxProjectConcurrentRequests {
		return AttachProjectRequest{}, domain.Invalid("max_concurrent_requests must be between 1 and 8")
	}
	return req, nil
}

func validateAttachTargetRequest(req AttachProjectRequest) error {
	if req.ProjectID != "" {
		if !validCanonicalNonNilUUID(req.ProjectID) {
			return domain.Invalid("invalid project_id UUID")
		}
		if req.Name != "" || req.Description != nil {
			return domain.Invalid("name and description cannot be set when attaching an existing project")
		}
		if req.RootPath != "" && !validCleanAbsolutePathArg(req.RootPath) {
			return domain.Invalid("root_path must be a clean absolute path")
		}
		return nil
	}
	if err := domain.ValidateText(req.Name, 1, 120); err != nil || strings.ContainsRune(req.Name, 0) {
		return domain.Invalid("name must be 1 to 120 valid UTF-8 characters")
	}
	if !validCleanAbsolutePathArg(req.RootPath) {
		return domain.Invalid("root_path must be a clean absolute path")
	}
	if req.Description != nil && (!utf8.ValidString(*req.Description) || len(*req.Description) > 16*1024 || strings.ContainsRune(*req.Description, 0)) {
		return domain.Invalid("description must be valid UTF-8 within 16 KiB")
	}
	return nil
}

func validateAttachExpectationRequest(req AttachProjectRequest) error {
	if req.ExpectedProjectVersion < 0 || (req.ExpectedProjectVersion > 0 && req.ProjectID == "") {
		return domain.Invalid("expected_project_version requires an existing project and positive version")
	}
	if req.ReviewMode != nil && !domain.ValidReviewMode(*req.ReviewMode) {
		return domain.Invalid("invalid review_mode")
	}
	if req.UpgradeReviewMode {
		if req.ProjectID == "" || req.ExpectedProjectVersion < 1 || req.ReviewMode == nil || *req.ReviewMode != domain.ReviewModeRevmux || req.Review == nil {
			return domain.Invalid("upgrade_review_mode requires project_id, expected_project_version, review_mode=revmux, and review")
		}
	}
	if req.ExpectedHead != "" && !domain.ValidGitRevision(req.ExpectedHead) {
		return domain.Invalid("expected_head must be a 40- or 64-character lowercase hex revision")
	}
	if req.ExpectedRepoCommonDir != "" && !validCleanAbsolutePathArg(req.ExpectedRepoCommonDir) {
		return domain.Invalid("expected_repo_common_dir must be a clean absolute path")
	}
	if req.ExpectedObjectFormat != "" && req.ExpectedObjectFormat != "sha1" && req.ExpectedObjectFormat != "sha256" {
		return domain.Invalid("expected_object_format must be sha1 or sha256")
	}
	return nil
}

func validateAttachProfileSelections(req AttachProjectRequest) error {
	if req.Coordinator.Name != "" || req.Coordinator.Version != "" {
		if err := validateProfileSelection(req.Coordinator, "coordinator"); err != nil {
			return err
		}
	}
	if err := validateProfileSelection(req.Developer, "developer"); err != nil {
		return err
	}
	if err := validateOptionalProfileSelection(req.Review, "review"); err != nil {
		return err
	}
	if err := validateOptionalProfileSelection(req.Research, "research"); err != nil {
		return err
	}
	return validateOptionalProfileSelection(req.DeliveryChecks, "delivery_checks")
}

func buildAttachMutation(key, method, path string, req AttachProjectRequest) (store.Mutation, error) {
	payload, err := json.Marshal(req)
	if err != nil {
		return store.Mutation{}, err
	}
	sum := sha256.Sum256(payload)
	return store.Mutation{
		Key:    key,
		Method: method,
		Path:   path,
		Hash:   hex.EncodeToString(sum[:]),
	}, nil
}

func (svc *ProjectAttachmentService) resolveAttachTarget(
	ctx context.Context,
	snap *ACPRuntimeSnapshot,
	req AttachProjectRequest,
) (canonicalRoot string, effectiveReviewMode domain.ReviewMode, err error) {
	if req.ProjectID == "" {
		mode := domain.ReviewModeCoordinator
		if req.ReviewMode != nil {
			mode = *req.ReviewMode
		}
		return req.RootPath, mode, nil
	}
	if _, hasStatic := snap.BaseConfig.Projects[req.ProjectID]; hasStatic {
		return "", "", domain.Conflict("project is statically configured in --acp-config and cannot be rebound")
	}
	proj, found, err := svc.store.Project(ctx, req.ProjectID)
	if err != nil {
		return "", "", err
	}
	if !found {
		return "", "", &domain.Error{Code: "not_found", Message: "project not found"}
	}
	if proj.Archived {
		return "", "", domain.Conflict("archived project cannot be attached")
	}
	if req.ExpectedProjectVersion != 0 && req.ExpectedProjectVersion != proj.Version {
		return "", "", domain.Conflict("registered project version changed since inspection")
	}
	if req.RootPath != "" && req.RootPath != proj.RootPath {
		return "", "", domain.Conflict("root_path does not match registered project root")
	}
	mode := proj.EffectiveReviewMode()
	if req.UpgradeReviewMode {
		if mode == domain.ReviewModeCoordinator {
			mode = domain.ReviewModeRevmux
		}
	} else if req.ReviewMode != nil && *req.ReviewMode != mode {
		return "", "", domain.Conflict("requested review_mode does not match registered project review_mode")
	}
	return proj.RootPath, mode, nil
}

type versionedProfile interface {
	Version() string
}

func pinCatalogProfile[T versionedProfile](catalog map[string]T, sel AttachProfileSelection, role string) (domain.ProfileRef, error) {
	prof, ok := catalog[sel.Name]
	if !ok {
		return domain.ProfileRef{}, domain.Conflict(role + " profile is not available in loaded ACP catalog")
	}
	ver := prof.Version()
	if sel.Version != "" && sel.Version != ver {
		return domain.ProfileRef{}, domain.Conflict(role + " profile version does not match loaded ACP catalog")
	}
	return domain.ProfileRef{Name: sel.Name, Version: ver}, nil
}

func pinOptionalCatalogProfile[T versionedProfile](catalog map[string]T, sel *AttachProfileSelection, role string) (*domain.ProfileRef, error) {
	if sel == nil {
		return nil, nil
	}
	ref, err := pinCatalogProfile(catalog, *sel, role)
	if err != nil {
		return nil, err
	}
	return &ref, nil
}

func resolveAttachProfileBindings(
	base acp.Config,
	req AttachProjectRequest,
	effectiveReviewMode domain.ReviewMode,
	canonicalRoot string,
) (domain.ProjectACPBinding, error) {
	var coordRef domain.ProfileRef
	if req.Coordinator.Name != "" || req.Coordinator.Version != "" {
		var err error
		coordRef, err = pinCatalogProfile(base.Profiles, req.Coordinator, "coordinator")
		if err != nil {
			return domain.ProjectACPBinding{}, err
		}
	}
	devRef, err := pinCatalogProfile(base.Profiles, req.Developer, "developer")
	if err != nil {
		return domain.ProjectACPBinding{}, err
	}
	if effectiveReviewMode == domain.ReviewModeRevmux && req.Review == nil {
		return domain.ProjectACPBinding{}, domain.Conflict("project review_mode revmux requires a review profile")
	}
	reviewRef, err := pinOptionalCatalogProfile(base.ReviewProfiles, req.Review, "review")
	if err != nil {
		return domain.ProjectACPBinding{}, err
	}
	researchRef, err := pinOptionalCatalogProfile(base.ResearchProfiles, req.Research, "research")
	if err != nil {
		return domain.ProjectACPBinding{}, err
	}
	checksRef, err := pinOptionalCatalogProfile(base.DeliveryCheckProfiles, req.DeliveryChecks, "delivery checks")
	if err != nil {
		return domain.ProjectACPBinding{}, err
	}
	return domain.ProjectACPBinding{
		ProjectID:             req.ProjectID,
		Version:               1,
		CanonicalRoot:         canonicalRoot,
		Coordinator:           coordRef,
		Developer:             devRef,
		Review:                reviewRef,
		Research:              researchRef,
		DeliveryChecks:        checksRef,
		MaxConcurrentRequests: req.MaxConcurrentRequests,
	}, nil
}

func (svc *ProjectAttachmentService) verifyAttachWorkspace(
	ctx context.Context,
	snap *ACPRuntimeSnapshot,
	canonicalRoot string,
	req AttachProjectRequest,
) (worktree.ProjectInspection, error) {
	manager := worktree.Manager{
		Store:          svc.store,
		DataDir:        svc.dataDir(),
		ForbiddenRoots: snap.ForbiddenRoots,
	}
	wsInspect := manager.InspectProject(ctx, canonicalRoot)
	if len(wsInspect.Issues) > 0 {
		return worktree.ProjectInspection{}, domain.Conflict(wsInspect.Issues[0].Message)
	}
	if !wsInspect.GitRepository || !wsInspect.HeadCommitPresent || !wsInspect.WorktreeConstraintsOK || wsInspect.RepoCommonDir == "" || wsInspect.HeadRevision == "" {
		return worktree.ProjectInspection{}, domain.Conflict("project workspace failed local Git or worktree readiness verification")
	}
	if unix.Access(canonicalRoot, unix.R_OK|unix.X_OK) != nil {
		return worktree.ProjectInspection{}, domain.Conflict("project root directory is not readable or traversable")
	}
	protected := make([]string, 0, len(snap.ForbiddenRoots)+4)
	protected = append(protected, snap.ForbiddenRoots...)
	protected = append(protected, nonEmptyPaths(svc.dataDir(), svc.paths.TokenFile, wsInspect.WorktreesRoot, ReviewsRoot(svc.dataDir()))...)
	for _, root := range protected {
		if homeOverlapsProject(root, canonicalRoot, wsInspect.RepoCommonDir) {
			return worktree.ProjectInspection{}, domain.Conflict("project root or Git common directory overlaps a protected Artel path")
		}
	}
	if req.ExpectedObjectFormat != "" && wsInspect.ObjectFormat != req.ExpectedObjectFormat {
		return worktree.ProjectInspection{}, domain.Conflict("repository Git object format does not match expected_object_format")
	}
	if req.ExpectedRepoCommonDir != "" && wsInspect.RepoCommonDir != req.ExpectedRepoCommonDir {
		return worktree.ProjectInspection{}, domain.Conflict("repository Git common directory does not match expected_repo_common_dir")
	}
	if req.ExpectedHead != "" && wsInspect.HeadRevision != req.ExpectedHead {
		return worktree.ProjectInspection{}, domain.Conflict("repository HEAD does not match expected_head")
	}
	return wsInspect, nil
}

func (svc *ProjectAttachmentService) verifyAttachLocalReadiness(
	ctx context.Context,
	snap *ACPRuntimeSnapshot,
	effectiveReviewMode domain.ReviewMode,
	proj acp.Project,
	canonicalRoot string,
	wsInspect worktree.ProjectInspection,
) error {
	if artelctlCheck := checkArtelctlExecutable(snap.BaseConfig.Artelctl); artelctlCheck.Status != CheckPass {
		return domain.Conflict(firstIssueMessage(artelctlCheck.Issues, "configured artelctl executable is not ready"))
	}
	repoRoots, err := collectRepositoryBoundaryRoots(ctx, canonicalRoot, "", wsInspect.RepoCommonDir)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			return err
		}
		return domain.Conflict("project repository worktree roots could not be verified")
	}
	for _, root := range daemonStatePathsExcludingWorktrees(svc.paths, svc.instance) {
		if pathOverlapsAnyRoot(root, repoRoots) {
			return domain.Conflict("project repository or linked worktree overlaps a protected Artel path")
		}
	}
	if wsInspect.WorktreesRoot != "" && pathOverlapsAnyRoot(wsInspect.WorktreesRoot, repositoryBoundaryRoots(canonicalRoot, wsInspect.RepoCommonDir)) {
		return domain.Conflict("project repository or linked worktree overlaps a protected Artel path")
	}
	if proj.HasCoordinator() {
		if coordCheck := svc.readiness.checkRoleProfileWithRoots(snap, proj.Coordinator, wsInspect.WorktreesRoot, repoRoots, repoRoots); coordCheck.Status != CheckPass {
			return domain.Conflict("coordinator profile not ready: " + firstIssueMessage(coordCheck.Issues, "profile check failed"))
		}
	}
	if devCheck := svc.readiness.checkRoleProfileWithRoots(snap, proj.Developer, wsInspect.WorktreesRoot, repoRoots, repoRoots); devCheck.Status != CheckPass {
		return domain.Conflict("developer profile not ready: " + firstIssueMessage(devCheck.Issues, "profile check failed"))
	}
	if proj.Review != nil || effectiveReviewMode == domain.ReviewModeRevmux {
		revCheck := svc.readiness.buildReviewCheckWithRoots(snap, effectiveReviewMode, true, true, proj.Review, canonicalRoot, wsInspect.RepoCommonDir, wsInspect.WorktreesRoot, repoRoots, true, nil)
		if revCheck.Status != CheckPass {
			return domain.Conflict("review profile not ready: " + firstIssueMessage(revCheck.Issues, "review check failed"))
		}
	}
	if proj.Research != nil {
		if err := svc.verifyAttachResearchReadiness(snap, proj, canonicalRoot, wsInspect.RepoCommonDir, wsInspect.WorktreesRoot, wsInspect.MainWorktreeRoot, repoRoots); err != nil {
			return err
		}
	}
	if proj.DeliveryChecks != nil {
		if err := verifyAttachDeliveryChecksReadiness(proj.DeliveryChecks, repoRoots, wsInspect.RepoCommonDir); err != nil {
			return err
		}
	}
	return nil
}

func (svc *ProjectAttachmentService) verifyAttachResearchReadiness(
	snap *ACPRuntimeSnapshot,
	proj acp.Project,
	canonicalRoot, repoCommonDir, worktreesRoot, mainWorktreeRoot string,
	repoRoots []string,
) error {
	if err := svc.readiness.checkResearchProjectPathsWithSnapshot(snap, canonicalRoot, repoCommonDir); err != nil {
		return err
	}
	if proj.Research.EffectiveMode() != acp.ResearchNative || !proj.Research.ValidNative() {
		return domain.Conflict("trusted research profile mode is unsupported")
	}
	if _, err := svc.readiness.checkNativeResearchProfileWithSnapshot(snap, "", proj, canonicalRoot, repoCommonDir, worktreesRoot, repoRoots, repoRoots); err != nil {
		return err
	}
	mainCheckout, _ := CanonicalMainCheckoutPath(canonicalRoot, repoCommonDir, mainWorktreeRoot)
	if err := ValidateNativeResearchPolicyFile(*proj.Research, mainCheckout); err != nil {
		return err
	}
	return verifyAttachResearchHostProbe(acp.ResearchNative)
}

func verifyAttachResearchHostProbe(mode acp.ResearchMode) error {
	err := probeResearchMode(mode)
	if err == nil {
		return nil
	}
	if errors.Is(err, acp.ErrResearchSupervisionUnavailable) {
		return domain.Conflict("research supervision is unavailable on this host; attach without a research profile to continue ordinary work")
	}
	return domain.Conflict("trusted research profile mode is unsupported")
}

// VerifyDeliveryChecksReadiness validates all commands in cfg without executing
// them, enforcing repository/worktree/common-dir boundaries and executable checks.
func VerifyDeliveryChecksReadiness(cfg *acp.DeliveryChecksConfig, protectedRoots []string, repoCommonDir string) error {
	return verifyAttachDeliveryChecksReadiness(cfg, protectedRoots, repoCommonDir)
}

func verifyAttachDeliveryChecksReadiness(cfg *acp.DeliveryChecksConfig, protectedRoots []string, repoCommonDir string) error {
	for _, chk := range cfg.Checks {
		if !acp.ValidDeliveryCheckCommand(chk.Command) {
			return domain.Conflict("delivery check profile command is invalid")
		}
		if _, err := resolveVerifiedCheckExecutable(chk.Command[0], protectedRoots, repoCommonDir); err != nil {
			var domErr *domain.Error
			if errors.As(err, &domErr) && domErr.Code == "conflict" {
				return domErr
			}
			return domain.Conflict("configured delivery check executable is not ready or not executable")
		}
	}
	return nil
}

func firstIssueMessage(issues []ReadinessIssue, fallback string) string {
	if len(issues) > 0 && issues[0].Message != "" {
		return issues[0].Message
	}
	return fallback
}

func buildStoreAttachInput(
	req AttachProjectRequest,
	effectiveReviewMode domain.ReviewMode,
	binding domain.ProjectACPBinding,
	headRevision string,
	allowedCheckNames map[string]bool,
) store.AttachProjectInput {
	in := store.AttachProjectInput{
		ExistingProjectID:         req.ProjectID,
		ExpectedProjectVersion:    req.ExpectedProjectVersion,
		Name:                      req.Name,
		ReviewMode:                effectiveReviewMode,
		UpgradeReviewMode:         req.UpgradeReviewMode,
		Binding:                   binding,
		HeadRevision:              headRevision,
		AllowedDeliveryCheckNames: allowedCheckNames,
	}
	if req.Description != nil {
		in.Description = *req.Description
	}
	if req.ProjectID != "" && req.ReviewMode != nil && !req.UpgradeReviewMode {
		in.ExpectedReviewMode = *req.ReviewMode
	}
	return in
}
