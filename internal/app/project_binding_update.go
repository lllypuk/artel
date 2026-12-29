package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"

	"github.com/lllypuk/artel/internal/acp"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
	"github.com/lllypuk/artel/internal/worktree"
)

// UpdateProjectBindingRequest is the owner-only input for atomically updating
// an existing durable project ACP binding (and optionally its review_mode)
// without recreating the project or restarting arteld.
type UpdateProjectBindingRequest struct {
	ExpectedBindingVersion int64                   `json:"expected_binding_version"`
	ExpectedProjectVersion int64                   `json:"expected_project_version,omitempty"`
	ExpectedHead           string                  `json:"expected_head,omitempty"`
	ExpectedRepoCommonDir  string                  `json:"expected_repo_common_dir,omitempty"`
	ExpectedObjectFormat   string                  `json:"expected_object_format,omitempty"`
	ReviewMode             *domain.ReviewMode      `json:"review_mode,omitempty"`
	Coordinator            *AttachProfileSelection `json:"coordinator,omitempty"`
	ClearCoordinator       bool                    `json:"clear_coordinator,omitempty"`
	Developer              *AttachProfileSelection `json:"developer,omitempty"`
	Review                 *AttachProfileSelection `json:"review,omitempty"`
	ClearReview            bool                    `json:"clear_review,omitempty"`
	Research               *AttachProfileSelection `json:"research,omitempty"`
	ClearResearch          bool                    `json:"clear_research,omitempty"`
	DeliveryChecks         *AttachProfileSelection `json:"delivery_checks,omitempty"`
	ClearDeliveryChecks    bool                    `json:"clear_delivery_checks,omitempty"`
	MaxConcurrentRequests  *int                    `json:"max_concurrent_requests,omitempty"`
}

// UpdateBinding validates local readiness, repository identity, acceptance
// check compatibility, and profile versions before atomically updating a
// project's durable ACP binding (and optional review_mode) and refreshing
// ACPRuntime without restarting arteld.
func (svc *ProjectAttachmentService) UpdateBinding(ctx context.Context, key, method, path, projectID string, req UpdateProjectBindingRequest) (store.Result, error) {
	return svc.updateBinding(ctx, key, method, path, projectID, req, false)
}

// ReplayUpdateBinding verifies an already-committed binding update receipt and
// runtime activation without mutating state when no receipt exists.
func (svc *ProjectAttachmentService) ReplayUpdateBinding(ctx context.Context, key, method, path, projectID string, req UpdateProjectBindingRequest) (store.Result, error) {
	return svc.updateBinding(ctx, key, method, path, projectID, req, true)
}

func (svc *ProjectAttachmentService) updateBinding(
	ctx context.Context,
	key, method, path, projectID string,
	req UpdateProjectBindingRequest,
	replayOnly bool,
) (store.Result, error) {
	if err := svc.checkDaemonAdmission(); err != nil {
		return store.Result{}, err
	}
	if !validCanonicalNonNilUUID(key) {
		return store.Result{}, domain.Invalid("Idempotency-Key must be a canonical UUID")
	}
	if !validCanonicalNonNilUUID(projectID) {
		return store.Result{}, domain.Invalid("invalid project_id UUID")
	}
	if err := validateUpdateBindingRequest(req); err != nil {
		return store.Result{}, err
	}
	m, err := buildUpdateBindingMutation(key, method, path, req)
	if err != nil {
		return store.Result{}, err
	}
	if existing, found, err := svc.store.LookupMutationReceipt(ctx, m); err != nil {
		return store.Result{}, err
	} else if found {
		if err := svc.refreshAndVerifyUpdatedBinding(ctx, existing, true); err != nil {
			return store.Result{}, err
		}
		return existing, nil
	}
	if replayOnly {
		return store.Result{}, domain.Conflict("no committed binding update for this idempotency key")
	}

	snap := svc.snapshot()
	if snap == nil || !snap.ACPLoaded {
		return store.Result{}, domain.Conflict("arteld is running without --acp-config; manual mode does not support ACP project binding updates")
	}
	if _, hasStatic := snap.BaseConfig.Projects[projectID]; hasStatic {
		return store.Result{}, domain.Conflict("project is statically configured in --acp-config and cannot be updated via API")
	}

	res, replayed, err := svc.commitUpdateBindingLocked(ctx, snap, m, projectID, req)
	if err != nil {
		return store.Result{}, err
	}
	if !replayed && svc.testHookAfterCommit != nil {
		if err := svc.testHookAfterCommit(ctx); err != nil {
			return store.Result{}, err
		}
	}
	if err := svc.refreshAndVerifyUpdatedBinding(ctx, res, replayed); err != nil {
		return store.Result{}, err
	}
	return res, nil
}

func (svc *ProjectAttachmentService) commitUpdateBindingLocked(
	ctx context.Context,
	snap *ACPRuntimeSnapshot,
	m store.Mutation,
	projectID string,
	req UpdateProjectBindingRequest,
) (res store.Result, replayed bool, err error) {
	if lockErr := svc.store.WithDeliveryPolicyLock(ctx, projectID, func() error {
		if existing, found, recErr := svc.store.LookupMutationReceipt(ctx, m); recErr != nil {
			return recErr
		} else if found {
			res = existing
			replayed = true
			return nil
		}
		updateIn, prepErr := svc.prepareAndVerifyUpdateBinding(ctx, snap, projectID, req)
		if prepErr != nil {
			return prepErr
		}
		if admErr := svc.checkDaemonAdmission(); admErr != nil {
			return admErr
		}
		var storeErr error
		res, replayed, storeErr = svc.store.UpdateProjectACPBinding(ctx, m, updateIn)
		return storeErr
	}); lockErr != nil {
		return store.Result{}, false, MapWorkspaceAPIError(lockErr)
	}
	return res, replayed, nil
}

func (svc *ProjectAttachmentService) refreshAndVerifyUpdatedBinding(ctx context.Context, res store.Result, replayed bool) error {
	if svc.runtime == nil {
		return nil
	}
	snap, err := svc.refreshRuntime(ctx)
	if err != nil {
		return err
	}
	var receipt domain.ProjectBindingUpdateReceipt
	if err := json.Unmarshal(res.Body, &receipt); err != nil {
		return &domain.Error{Code: "daemon_unavailable", Message: "updated project binding activation could not be verified"}
	}
	return verifyActiveBindingSnapshot(snap, receipt.Binding, replayed)
}

func buildUpdateBindingMutation(key, method, path string, req UpdateProjectBindingRequest) (store.Mutation, error) {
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

func validateUpdateBindingRequest(req UpdateProjectBindingRequest) error {
	if req.ExpectedBindingVersion < 1 {
		return domain.Invalid("expected_binding_version must be positive")
	}
	if req.ExpectedProjectVersion < 0 {
		return domain.Invalid("expected_project_version must be positive")
	}
	if req.ReviewMode != nil {
		if !domain.ValidReviewMode(*req.ReviewMode) {
			return domain.Invalid("invalid review_mode")
		}
		if req.ExpectedProjectVersion < 1 {
			return domain.Invalid("expected_project_version is required when updating review_mode")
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
	if req.MaxConcurrentRequests != nil && (*req.MaxConcurrentRequests < 1 || *req.MaxConcurrentRequests > domain.MaxProjectConcurrentRequests) {
		return domain.Invalid("max_concurrent_requests must be between 1 and 8")
	}
	if err := validateUpdateBindingProfileFields(req); err != nil {
		return err
	}
	if !hasUpdateBindingChange(req) {
		return domain.Invalid("at least one binding field or review_mode must be specified")
	}
	return nil
}

func validateUpdateBindingProfileFields(req UpdateProjectBindingRequest) error {
	if req.Coordinator != nil && req.ClearCoordinator {
		return domain.Invalid("coordinator and clear_coordinator are mutually exclusive")
	}
	if req.Review != nil && req.ClearReview {
		return domain.Invalid("review and clear_review are mutually exclusive")
	}
	if req.Research != nil && req.ClearResearch {
		return domain.Invalid("research and clear_research are mutually exclusive")
	}
	if req.DeliveryChecks != nil && req.ClearDeliveryChecks {
		return domain.Invalid("delivery_checks and clear_delivery_checks are mutually exclusive")
	}
	if err := validateOptionalProfileSelection(req.Coordinator, "coordinator"); err != nil {
		return err
	}
	if err := validateOptionalProfileSelection(req.Developer, "developer"); err != nil {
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

func hasUpdateBindingChange(req UpdateProjectBindingRequest) bool {
	return req.ReviewMode != nil ||
		req.Coordinator != nil || req.ClearCoordinator ||
		req.Developer != nil ||
		req.Review != nil || req.ClearReview ||
		req.Research != nil || req.ClearResearch ||
		req.DeliveryChecks != nil || req.ClearDeliveryChecks ||
		req.MaxConcurrentRequests != nil
}

func (svc *ProjectAttachmentService) prepareAndVerifyUpdateBinding(
	ctx context.Context,
	snap *ACPRuntimeSnapshot,
	projectID string,
	req UpdateProjectBindingRequest,
) (store.UpdateProjectACPBindingInput, error) {
	proj, found, err := svc.store.Project(ctx, projectID)
	if err != nil {
		return store.UpdateProjectACPBindingInput{}, err
	}
	if !found {
		return store.UpdateProjectACPBindingInput{}, &domain.Error{Code: "not_found", Message: "project not found"}
	}
	if proj.Archived {
		return store.UpdateProjectACPBindingInput{}, domain.Conflict("archived project binding cannot be updated")
	}
	if req.ExpectedProjectVersion > 0 && proj.Version != req.ExpectedProjectVersion {
		return store.UpdateProjectACPBindingInput{}, domain.Conflict("registered project version changed since inspection")
	}
	curBinding, hasBinding, err := svc.store.ProjectACPBinding(ctx, projectID)
	if err != nil {
		return store.UpdateProjectACPBindingInput{}, err
	}
	if !hasBinding {
		return store.UpdateProjectACPBindingInput{}, domain.Conflict("project does not have a durable ACP binding")
	}
	if curBinding.Version != req.ExpectedBindingVersion {
		return store.UpdateProjectACPBindingInput{}, domain.Conflict("project ACP binding version changed since inspection")
	}

	effectiveMode := proj.EffectiveReviewMode()
	if req.ReviewMode != nil {
		effectiveMode = *req.ReviewMode
	}
	candidateBinding, err := applyUpdateBindingSelections(snap.BaseConfig, curBinding, proj.RootPath, effectiveMode, req)
	if err != nil {
		return store.UpdateProjectACPBindingInput{}, err
	}
	wsInspect, err := svc.verifyAttachWorkspace(ctx, snap, proj.RootPath, AttachProjectRequest{
		ExpectedHead:          req.ExpectedHead,
		ExpectedRepoCommonDir: req.ExpectedRepoCommonDir,
		ExpectedObjectFormat:  req.ExpectedObjectFormat,
	})
	if err != nil {
		return store.UpdateProjectACPBindingInput{}, err
	}
	if err := verifyUpdateBindingRepoIdentity(curBinding, proj.RootPath, wsInspect); err != nil {
		return store.UpdateProjectACPBindingInput{}, err
	}
	if candidateBinding.ObjectFormat == "" {
		candidateBinding.ObjectFormat = wsInspect.ObjectFormat
	}

	candidateProj, issues := acp.ValidateCandidateBinding(snap.BaseConfig, snap.Resolved.Config.Projects, candidateBinding)
	if len(issues) > 0 {
		return store.UpdateProjectACPBindingInput{}, domain.Conflict(issues[0].Message)
	}
	if err := svc.verifyAttachLocalReadiness(ctx, snap, effectiveMode, candidateProj, proj.RootPath, wsInspect); err != nil {
		return store.UpdateProjectACPBindingInput{}, err
	}
	allowedCheckNames := deliveryCheckNameSet(candidateProj.DeliveryChecks)
	if err := checkAcceptanceChecksAgainstVerifier(proj.AcceptanceChecks, candidateProj.DeliveryChecks, allowedCheckNames); err != nil {
		return store.UpdateProjectACPBindingInput{}, err
	}
	return store.UpdateProjectACPBindingInput{
		ProjectID:                 projectID,
		ExpectedBindingVersion:    req.ExpectedBindingVersion,
		ExpectedProjectVersion:    req.ExpectedProjectVersion,
		ReviewMode:                req.ReviewMode,
		Binding:                   candidateBinding,
		HeadRevision:              wsInspect.HeadRevision,
		AllowedDeliveryCheckNames: allowedCheckNames,
	}, nil
}

func verifyUpdateBindingRepoIdentity(cur domain.ProjectACPBinding, projectRoot string, ws worktree.ProjectInspection) error {
	if cur.CanonicalRoot != "" && projectRoot != cur.CanonicalRoot {
		return domain.Conflict("project repository identity changed; cannot update ACP binding")
	}
	if cur.RepoCommonDir != "" && ws.RepoCommonDir != cur.RepoCommonDir {
		return domain.Conflict("project repository identity changed; cannot update ACP binding")
	}
	if cur.ObjectFormat != "" && ws.ObjectFormat != cur.ObjectFormat {
		return domain.Conflict("project repository identity changed; cannot update ACP binding")
	}
	return nil
}

func applyUpdateBindingSelections(
	base acp.Config,
	cur domain.ProjectACPBinding,
	canonicalRoot string,
	effectiveMode domain.ReviewMode,
	req UpdateProjectBindingRequest,
) (domain.ProjectACPBinding, error) {
	next := cur
	if next.CanonicalRoot == "" {
		next.CanonicalRoot = canonicalRoot
	}
	if err := applyUpdateRoleProfiles(base, &next, req); err != nil {
		return domain.ProjectACPBinding{}, err
	}
	if err := applyUpdateOptionalProfiles(base, &next, req); err != nil {
		return domain.ProjectACPBinding{}, err
	}
	if req.MaxConcurrentRequests != nil {
		next.MaxConcurrentRequests = *req.MaxConcurrentRequests
	}
	if effectiveMode == domain.ReviewModeRevmux && next.Review == nil {
		return domain.ProjectACPBinding{}, domain.Conflict("project review_mode revmux requires a review profile")
	}
	return next, nil
}

func applyUpdateRoleProfiles(base acp.Config, next *domain.ProjectACPBinding, req UpdateProjectBindingRequest) error {
	if req.ClearCoordinator {
		next.Coordinator = domain.ProfileRef{}
	} else if req.Coordinator != nil {
		ref, err := pinCatalogProfile(base.Profiles, *req.Coordinator, "coordinator")
		if err != nil {
			return err
		}
		next.Coordinator = ref
	}
	if req.Developer != nil {
		ref, err := pinCatalogProfile(base.Profiles, *req.Developer, "developer")
		if err != nil {
			return err
		}
		next.Developer = ref
	}
	return nil
}

func applyUpdateOptionalProfiles(base acp.Config, next *domain.ProjectACPBinding, req UpdateProjectBindingRequest) error {
	if req.ClearReview {
		next.Review = nil
	} else if req.Review != nil {
		ref, err := pinOptionalCatalogProfile(base.ReviewProfiles, req.Review, "review")
		if err != nil {
			return err
		}
		next.Review = ref
	}
	if req.ClearResearch {
		next.Research = nil
	} else if req.Research != nil {
		ref, err := pinOptionalCatalogProfile(base.ResearchProfiles, req.Research, "research")
		if err != nil {
			return err
		}
		next.Research = ref
	}
	if req.ClearDeliveryChecks {
		next.DeliveryChecks = nil
	} else if req.DeliveryChecks != nil {
		ref, err := pinOptionalCatalogProfile(base.DeliveryCheckProfiles, req.DeliveryChecks, "delivery checks")
		if err != nil {
			return err
		}
		next.DeliveryChecks = ref
	}
	return nil
}

func deliveryCheckNameSet(cfg *acp.DeliveryChecksConfig) map[string]bool {
	if cfg == nil {
		return nil
	}
	out := make(map[string]bool, len(cfg.Checks))
	for name := range cfg.Checks {
		out[name] = true
	}
	return out
}

func checkAcceptanceChecksAgainstVerifier(checks []domain.AcceptanceCheckSpec, cfg *acp.DeliveryChecksConfig, allowed map[string]bool) error {
	if len(checks) == 0 {
		return nil
	}
	if cfg == nil {
		return domain.Conflict("cannot clear delivery_checks while project has required acceptance_checks")
	}
	for _, spec := range checks {
		if !allowed[spec.Profile] {
			return domain.Conflict("project acceptance_checks require delivery_checks profile " + spec.Profile)
		}
	}
	return nil
}
