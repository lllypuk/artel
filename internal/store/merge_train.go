package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

const (
	mergeTrainItemMethod     = "MERGE_TRAIN_ITEM"
	mergeTrainGroupMethod    = "MERGE_TRAIN_GROUP"
	mergeTrainActionMethod   = "MERGE_TRAIN_ACTION"
	mergeTrainResolveMethod  = "MERGE_TRAIN_RESOLVE"
	mergeTrainApprovalMethod = "MERGE_TRAIN_APPROVAL"
)

var mergeTrainSchemaQueries = []string{
	"SELECT seq,id,project_id,repo_queue_key,source_project_root,source_repo_common_dir,target_branch,delivery_group_id,delivery_unit_id,initial_request_id,current_request_id,revision_seq,approval_version,depends_on_json,plan_final_check_profile,review_required,state,wait_reason,block_reason,stale_reason,delivery_branch,candidate_gen,base_revision,source_request_revision,assembled_revision,checks_passed,checks_summary,review_passed,review_ref,epic_check_required,epic_check_passed,epic_check_summary,epic_review_passed,epic_review_ref,mr_id,mr_iid,mr_url,mr_state,mr_base_revision,mr_head_revision,ci_status,ci_base_revision,ci_head_revision,ci_summary,merged_revision,merged_at,local_checks_ms,review_ms,ci_ms,queue_wait_ms,queue_wait_started_at,ci_started_at,version,enqueued_at,created_at,updated_at FROM merge_train_items LIMIT 0",
	"SELECT id,item_id,attempt_number,candidate_gen,request_id,approval_version,base_revision,source_request_revision,assembled_revision,outcome,checks_passed,checks_summary,review_passed,review_ref,epic_check_ran,epic_check_passed,epic_check_summary,epic_review_passed,epic_review_ref,ci_status,ci_summary,invalidated_reason,local_checks_ms,review_ms,ci_ms,started_at,finished_at FROM merge_train_attempts LIMIT 0",
	"SELECT seq,id,item_id,project_id,action,intent_key,candidate_gen,state,expected_base_revision,expected_head_revision,mr_id,mr_iid,mr_url,external_ref,merged_revision,outcome_summary,unknown_reason,failure_reason,resolution,resolution_reason,version,started_at,finished_at,resolved_at FROM merge_train_intents LIMIT 0",
	"SELECT item_id,request_id,revision_seq,attached_at FROM merge_train_revisions LIMIT 0",
	"SELECT item_id,delivery_branch,operation,previous_revision,target_revision,updated_at FROM merge_train_ref_intents LIMIT 0",
}

func migrateMergeTrainV42(ctx context.Context, tx *sql.Tx, version int) error {
	if version < 42 {
		if _, err := tx.ExecContext(ctx, v42Schema); err != nil {
			return fmt.Errorf("upgrade merge train schema v42: %w", err)
		}
	}
	return requireSchemaQueries(ctx, tx, mergeTrainSchemaQueries, "invalid merge train v42 schema")
}

// EnqueueMergeTrainItemInput registers one Request as a task MR slot on a
// sequential (repo_queue_key, target_branch) merge train.
type EnqueueMergeTrainItemInput struct {
	Actor                          string   `json:"-"`
	ProjectID                      string   `json:"project_id"`
	RequestID                      string   `json:"request_id"`
	TargetBranch                   string   `json:"target_branch,omitempty"`
	RepoQueueKey                   string   `json:"repo_queue_key"`
	SourceProjectRoot              string   `json:"-"`
	SourceRepoCommonDir            string   `json:"-"`
	DeliveryGroupID                string   `json:"delivery_group_id,omitempty"`
	DeliveryUnitID                 string   `json:"delivery_unit_id,omitempty"`
	DependsOn                      []string `json:"depends_on,omitempty"`
	PlanFinalCheckProfile          string   `json:"plan_final_check_profile,omitempty"`
	ApprovalVersion                int64    `json:"approval_version,omitempty"`
	RuntimeExternalDeliveryEnabled bool     `json:"-"`
}

// EnqueueMergeTrainGroupInput enqueues all units of a separate_prs
// DeliveryGroup as individual task MR items preserving unit dependencies.
type EnqueueMergeTrainGroupInput struct {
	Actor                          string `json:"-"`
	ProjectID                      string `json:"project_id"`
	GroupID                        string `json:"delivery_group_id"`
	RepoQueueKey                   string `json:"repo_queue_key"`
	SourceProjectRoot              string `json:"-"`
	SourceRepoCommonDir            string `json:"-"`
	PlanFinalCheckProfile          string `json:"plan_final_check_profile,omitempty"`
	ApprovalVersion                int64  `json:"approval_version,omitempty"`
	RuntimeExternalDeliveryEnabled bool   `json:"-"`
}

// AttachMergeTrainFixInput binds a replacement/follow-up closed Request to an
// existing merge train item so review/CI fixes stay in the same MR.
type AttachMergeTrainFixInput struct {
	Actor                          string `json:"-"`
	ExpectedVersion                int64  `json:"expected_version"`
	RequestID                      string `json:"request_id"`
	RuntimeExternalDeliveryEnabled bool   `json:"-"`
}

// DecideMergeTrainItemInput records an explicit owner decision for an item in
// needs_decision (or cancels an item).
type DecideMergeTrainItemInput struct {
	Actor                          string                          `json:"-"`
	ExpectedVersion                int64                           `json:"expected_version"`
	Action                         domain.MergeTrainDecisionAction `json:"action"`
	Reason                         string                          `json:"reason"`
	RuntimeExternalDeliveryEnabled bool                            `json:"-"`
}

// CancelMergeTrainItemInput cancels a non-terminal merge train item.
type CancelMergeTrainItemInput struct {
	Actor                          string `json:"-"`
	ExpectedVersion                int64  `json:"expected_version"`
	Reason                         string `json:"reason"`
	RuntimeExternalDeliveryEnabled bool   `json:"-"`
}

// BumpMergeTrainApprovalInput updates approval_version on an item and
// invalidates prior verification verdicts.
type BumpMergeTrainApprovalInput struct {
	Actor                          string `json:"-"`
	ExpectedVersion                int64  `json:"expected_version"`
	ApprovalVersion                int64  `json:"approval_version"`
	Reason                         string `json:"reason"`
	RuntimeExternalDeliveryEnabled bool   `json:"-"`
}

// MergeTrainQueueQuery filters MergeTrainQueueView reads.
type MergeTrainQueueQuery struct {
	ProjectID                      string
	RepoQueueKey                   string
	TargetBranch                   string
	RuntimeExternalDeliveryEnabled bool
}

// MergeTrainItemSource bundles internal repo binding and current request
// provenance needed by app/worktree layers (never serialized publicly).
type MergeTrainItemSource struct {
	Item                            domain.MergeTrainItem
	ProjectRoot                     string
	RepoCommonDir                   string
	RequestState                    string
	RequestResultRev                string
	RequestWorkspace                RequestWorkspace
	HasRequestWorkspace             bool
	RequestCards                    []domain.VerifiedCard
	EffectivePolicy                 domain.DeliveryPermissions
	GroupingPolicyAllowed           bool
	ProjectRootMatchesCurrent       bool
	ReviewRequiredNow               bool
	CurrentCandidateBranchPublished bool
	LastPublishedHeadRevision       string
}

func validateEnqueueItemPublicInput(in EnqueueMergeTrainItemInput) (string, int64, []string, error) {
	if err := domain.AuthorizeMergeTrainActor(in.Actor); err != nil {
		return "", 0, nil, err
	}
	if !observerUUID(in.ProjectID) || !observerUUID(in.RequestID) {
		return "", 0, nil, domain.Invalid("canonical project and request UUIDs required")
	}
	targetBranch := strings.TrimSpace(in.TargetBranch)
	if targetBranch == "" {
		targetBranch = domain.DefaultDeliveryTargetBranch
	}
	if !domain.ValidDeliveryBranchName(targetBranch) {
		return "", 0, nil, domain.Invalid("invalid target_branch")
	}
	if !domain.ValidMergeTrainProfileName(in.PlanFinalCheckProfile) {
		return "", 0, nil, domain.Invalid("invalid plan_final_check_profile")
	}
	approvalVersion := in.ApprovalVersion
	if approvalVersion == 0 {
		approvalVersion = 1
	}
	if approvalVersion < 1 {
		return "", 0, nil, domain.Invalid("positive approval_version required")
	}
	deps := make([]string, 0, len(in.DependsOn))
	seen := make(map[string]bool, len(in.DependsOn))
	for _, dep := range in.DependsOn {
		if !observerUUID(dep) {
			return "", 0, nil, domain.Invalid("canonical dependency item UUID required")
		}
		if seen[dep] {
			continue
		}
		seen[dep] = true
		deps = append(deps, dep)
	}
	return targetBranch, approvalVersion, deps, nil
}

func validateEnqueueItemInput(in EnqueueMergeTrainItemInput) (string, int64, []string, error) {
	targetBranch, approvalVersion, deps, err := validateEnqueueItemPublicInput(in)
	if err != nil {
		return "", 0, nil, err
	}
	if in.RepoQueueKey == "" || len(in.RepoQueueKey) > 128 {
		return "", 0, nil, domain.Invalid("canonical repo_queue_key required")
	}
	return targetBranch, approvalVersion, deps, nil
}

func enqueueMergeTrainItemMutation(key string, in EnqueueMergeTrainItemInput, targetBranch string, approvalVersion int64, deps []string) Mutation {
	return Mutation{
		Key:    key,
		Method: mergeTrainItemMethod,
		Path:   "/acp/v1/projects/" + in.ProjectID + "/merge-train/items",
		Hash: HashDeliveryGroupPayload(struct {
			ProjectID             string   `json:"project_id"`
			RequestID             string   `json:"request_id"`
			TargetBranch          string   `json:"target_branch"`
			DeliveryGroupID       string   `json:"delivery_group_id,omitempty"`
			DeliveryUnitID        string   `json:"delivery_unit_id,omitempty"`
			DependsOn             []string `json:"depends_on,omitempty"`
			PlanFinalCheckProfile string   `json:"plan_final_check_profile,omitempty"`
			ApprovalVersion       int64    `json:"approval_version"`
		}{
			ProjectID:             in.ProjectID,
			RequestID:             in.RequestID,
			TargetBranch:          targetBranch,
			DeliveryGroupID:       in.DeliveryGroupID,
			DeliveryUnitID:        in.DeliveryUnitID,
			DependsOn:             deps,
			PlanFinalCheckProfile: in.PlanFinalCheckProfile,
			ApprovalVersion:       approvalVersion,
		}),
	}
}

// LookupEnqueueMergeTrainItemReceipt checks for a previously committed enqueue
// receipt keyed to normalized public request fields before live Git inspection.
func (s *Store) LookupEnqueueMergeTrainItemReceipt(ctx context.Context, key string, in EnqueueMergeTrainItemInput) (Result, bool, error) {
	if !observerUUID(key) {
		return Result{}, false, domain.Invalid("canonical Idempotency-Key required")
	}
	targetBranch, approvalVersion, deps, err := validateEnqueueItemPublicInput(in)
	if err != nil {
		return Result{}, false, err
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return Result{}, false, err
	}
	defer func() { _ = tx.Rollback() }()
	res, ok, err := lookupMutationReceiptTx(ctx, tx, enqueueMergeTrainItemMutation(key, in, targetBranch, approvalVersion, deps))
	if err != nil {
		return Result{}, false, err
	}
	return res, ok, tx.Commit()
}

// EnqueueMergeTrainItem creates one task MR queue slot in an immediate
// transaction with idempotency receipt protection.
func (s *Store) EnqueueMergeTrainItem(ctx context.Context, key string, in EnqueueMergeTrainItemInput) (Result, error) {
	if !observerUUID(key) {
		return Result{}, domain.Invalid("canonical Idempotency-Key required")
	}
	targetBranch, approvalVersion, deps, err := validateEnqueueItemInput(in)
	if err != nil {
		return Result{}, err
	}
	m := enqueueMergeTrainItemMutation(key, in, targetBranch, approvalVersion, deps)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = tx.Rollback() }()
	if replay, ok, err := lookupMutationReceiptTx(ctx, tx, m); err != nil || ok {
		if err != nil {
			return Result{}, err
		}
		return replay, tx.Commit()
	}
	if err := writableProjectTx(ctx, tx, in.ProjectID); err != nil {
		return Result{}, err
	}
	now := s.acpNow().Format(time.RFC3339Nano)
	itemID, err := insertMergeTrainItemTx(ctx, tx, insertMergeTrainItemArgs{
		projectID:             in.ProjectID,
		requestID:             in.RequestID,
		targetBranch:          targetBranch,
		repoQueueKey:          in.RepoQueueKey,
		sourceProjectRoot:     in.SourceProjectRoot,
		sourceRepoCommonDir:   in.SourceRepoCommonDir,
		deliveryGroupID:       in.DeliveryGroupID,
		deliveryUnitID:        in.DeliveryUnitID,
		dependsOn:             deps,
		planFinalCheckProfile: in.PlanFinalCheckProfile,
		approvalVersion:       approvalVersion,
		now:                   now,
	})
	if err != nil {
		return Result{}, err
	}
	detail, err := loadMergeTrainItemDetailTx(ctx, tx, itemID, in.RuntimeExternalDeliveryEnabled)
	if err != nil {
		return Result{}, err
	}
	return commitMergeTrainReceiptTx(ctx, tx, m, 201, detail)
}

func validateEnqueueGroupPublicInput(key string, in EnqueueMergeTrainGroupInput) (int64, error) {
	if err := domain.AuthorizeMergeTrainActor(in.Actor); err != nil {
		return 0, err
	}
	if !observerUUID(key) || !observerUUID(in.ProjectID) || !observerUUID(in.GroupID) {
		return 0, domain.Invalid("canonical project, group, and idempotency UUIDs required")
	}
	if !domain.ValidMergeTrainProfileName(in.PlanFinalCheckProfile) {
		return 0, domain.Invalid("invalid plan_final_check_profile")
	}
	approvalVersion := in.ApprovalVersion
	if approvalVersion == 0 {
		approvalVersion = 1
	}
	if approvalVersion < 1 {
		return 0, domain.Invalid("positive approval_version required")
	}
	return approvalVersion, nil
}

func validateEnqueueGroupInput(key string, in EnqueueMergeTrainGroupInput) (int64, error) {
	approvalVersion, err := validateEnqueueGroupPublicInput(key, in)
	if err != nil {
		return 0, err
	}
	if in.RepoQueueKey == "" || len(in.RepoQueueKey) > 128 {
		return 0, domain.Invalid("canonical repo_queue_key required")
	}
	return approvalVersion, nil
}

func enqueueMergeTrainGroupMutation(key string, in EnqueueMergeTrainGroupInput, approvalVersion int64) Mutation {
	return Mutation{
		Key:    key,
		Method: mergeTrainGroupMethod,
		Path:   "/acp/v1/projects/" + in.ProjectID + "/merge-train/items",
		Hash: HashDeliveryGroupPayload(struct {
			ProjectID             string `json:"project_id"`
			GroupID               string `json:"delivery_group_id"`
			PlanFinalCheckProfile string `json:"plan_final_check_profile,omitempty"`
			ApprovalVersion       int64  `json:"approval_version"`
		}{
			ProjectID:             in.ProjectID,
			GroupID:               in.GroupID,
			PlanFinalCheckProfile: in.PlanFinalCheckProfile,
			ApprovalVersion:       approvalVersion,
		}),
	}
}

// LookupEnqueueMergeTrainGroupReceipt checks for a previously committed group
// enqueue receipt keyed to normalized public request fields before live Git inspection.
func (s *Store) LookupEnqueueMergeTrainGroupReceipt(ctx context.Context, key string, in EnqueueMergeTrainGroupInput) (Result, bool, error) {
	approvalVersion, err := validateEnqueueGroupPublicInput(key, in)
	if err != nil {
		return Result{}, false, err
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return Result{}, false, err
	}
	defer func() { _ = tx.Rollback() }()
	res, ok, err := lookupMutationReceiptTx(ctx, tx, enqueueMergeTrainGroupMutation(key, in, approvalVersion))
	if err != nil {
		return Result{}, false, err
	}
	return res, ok, tx.Commit()
}

func validateGroupForMergeTrain(detail domain.DeliveryGroupDetail, projectID string) error {
	if detail.Group.ProjectID != projectID {
		return domain.Conflict("delivery group belongs to a different project")
	}
	if detail.Group.DecisionState == domain.DeliveryGroupDecisionAwaiting {
		return domain.Conflict("delivery group awaits grouping decision before enqueueing merge train")
	}
	if detail.Group.ResolvedStrategy != domain.DeliveryGroupingStrategySeparatePRs {
		return domain.Conflict("task merge train requires delivery group in separate_prs strategy")
	}
	if !detail.ModeAllowedNow {
		return domain.Conflict("delivery group strategy separate_prs is not allowed by current project grouping policy")
	}
	if len(detail.Units) == 0 {
		return domain.Conflict("delivery group has no delivery units")
	}
	return nil
}

func isMergeTrainGroupAllowedNowTx(ctx context.Context, tx *sql.Tx, deliveryGroupID string) (bool, error) {
	if deliveryGroupID == "" {
		return true, nil
	}
	detail, err := loadDeliveryGroupDetailTx(ctx, tx, deliveryGroupID)
	if err != nil {
		var dErr *domain.Error
		if errors.Is(err, sql.ErrNoRows) || (errors.As(err, &dErr) && dErr.Code == "not_found") {
			return false, nil
		}
		return false, err
	}
	return detail.ModeAllowedNow && detail.Group.ResolvedStrategy == domain.DeliveryGroupingStrategySeparatePRs, nil
}

// EnqueueMergeTrainGroup atomically enqueues every unit of a separate_prs
// DeliveryGroup (one request = one MR) preserving unit dependencies.
func (s *Store) EnqueueMergeTrainGroup(ctx context.Context, key string, in EnqueueMergeTrainGroupInput) (Result, error) {
	approvalVersion, err := validateEnqueueGroupInput(key, in)
	if err != nil {
		return Result{}, err
	}
	m := enqueueMergeTrainGroupMutation(key, in, approvalVersion)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = tx.Rollback() }()
	if replay, ok, err := lookupMutationReceiptTx(ctx, tx, m); err != nil || ok {
		if err != nil {
			return Result{}, err
		}
		return replay, tx.Commit()
	}
	if err := writableProjectTx(ctx, tx, in.ProjectID); err != nil {
		return Result{}, err
	}
	detail, err := loadDeliveryGroupDetailTx(ctx, tx, in.GroupID)
	if err != nil {
		return Result{}, err
	}
	if err := validateGroupForMergeTrain(detail, in.ProjectID); err != nil {
		return Result{}, err
	}
	createdIDs, err := enqueueDeliveryGroupUnitsTx(ctx, tx, detail, in, approvalVersion, s.acpNow().Format(time.RFC3339Nano))
	if err != nil {
		return Result{}, err
	}
	return finalizeEnqueueGroupTx(ctx, tx, m, detail.Group.ID, createdIDs, in.RuntimeExternalDeliveryEnabled)
}

func verifyGroupFinalVerificationPolicyTx(ctx context.Context, tx *sql.Tx, detail domain.DeliveryGroupDetail, profile string) error {
	if profile != "" {
		return nil
	}
	// Find all units that are depended upon by another unit; every unit NOT in
	// dependedOn is a terminal candidate that can merge last and MUST have
	// mandatory review when no plan_final_check_profile is configured.
	dependedOn := make(map[string]bool, len(detail.Units))
	for _, u := range detail.Units {
		for _, depID := range u.Unit.DependsOnUnits {
			dependedOn[depID] = true
		}
	}
	for _, u := range detail.Units {
		if dependedOn[u.Unit.ID] {
			continue
		}
		revReq := u.ReviewRequired
		if !revReq && len(u.Members) == 1 {
			req, err := loadWorkRequestTx(ctx, tx, u.Members[0].RequestID)
			if err != nil {
				return err
			}
			revReq, err = effectiveRequestReviewRequiredTx(ctx, tx, req)
			if err != nil {
				return err
			}
		}
		if !revReq {
			return domain.Conflict("separate_prs merge train group requires plan_final_check_profile or mandatory revmux review on every terminal unit")
		}
	}
	return nil
}

func enqueueDeliveryGroupUnitsTx(ctx context.Context, tx *sql.Tx, detail domain.DeliveryGroupDetail, in EnqueueMergeTrainGroupInput, approvalVersion int64, now string) ([]string, error) {
	if err := verifyGroupFinalVerificationPolicyTx(ctx, tx, detail, in.PlanFinalCheckProfile); err != nil {
		return nil, err
	}
	unitToItemID := make(map[string]string, len(detail.Units))
	createdIDs := make([]string, 0, len(detail.Units))
	for _, u := range detail.Units {
		if len(u.Members) != 1 {
			return nil, domain.Conflict("each merge train unit must contain exactly one request")
		}
		depItems := make([]string, 0, len(u.Unit.DependsOnUnits))
		for _, depUnitID := range u.Unit.DependsOnUnits {
			depItemID, ok := unitToItemID[depUnitID]
			if !ok {
				return nil, domain.Conflict("delivery unit dependency order invalid")
			}
			depItems = append(depItems, depItemID)
		}
		itemID, err := insertMergeTrainItemTx(ctx, tx, insertMergeTrainItemArgs{
			projectID:             in.ProjectID,
			requestID:             u.Members[0].RequestID,
			targetBranch:          detail.Group.TargetBranch,
			repoQueueKey:          in.RepoQueueKey,
			sourceProjectRoot:     in.SourceProjectRoot,
			sourceRepoCommonDir:   in.SourceRepoCommonDir,
			deliveryGroupID:       detail.Group.ID,
			deliveryUnitID:        u.Unit.ID,
			dependsOn:             depItems,
			planFinalCheckProfile: in.PlanFinalCheckProfile,
			approvalVersion:       approvalVersion,
			extraReviewRequired:   u.ReviewRequired,
			now:                   now,
		})
		if err != nil {
			return nil, err
		}
		unitToItemID[u.Unit.ID] = itemID
		createdIDs = append(createdIDs, itemID)
	}
	return createdIDs, nil
}

func finalizeEnqueueGroupTx(ctx context.Context, tx *sql.Tx, m Mutation, groupID string, createdIDs []string, externalEnabled bool) (Result, error) {
	items := make([]domain.MergeTrainItem, 0, len(createdIDs))
	for _, id := range createdIDs {
		d, err := loadMergeTrainItemDetailTx(ctx, tx, id, externalEnabled)
		if err != nil {
			return Result{}, err
		}
		items = append(items, d.Item)
	}
	planProgress, err := computeMergeTrainPlanProgressTx(ctx, tx, groupID)
	if err != nil {
		return Result{}, err
	}
	return commitMergeTrainReceiptTx(ctx, tx, m, 201, struct {
		GroupID      string                        `json:"delivery_group_id"`
		Items        []domain.MergeTrainItem       `json:"items"`
		PlanProgress domain.MergeTrainPlanProgress `json:"plan_progress"`
	}{
		GroupID:      groupID,
		Items:        items,
		PlanProgress: planProgress,
	})
}

type insertMergeTrainItemArgs struct {
	projectID             string
	requestID             string
	targetBranch          string
	repoQueueKey          string
	sourceProjectRoot     string
	sourceRepoCommonDir   string
	deliveryGroupID       string
	deliveryUnitID        string
	dependsOn             []string
	planFinalCheckProfile string
	approvalVersion       int64
	extraReviewRequired   bool
	now                   string
}

func validateEnqueueRequestTx(ctx context.Context, tx *sql.Tx, projectID, requestID string) (domain.Request, error) {
	req, err := loadWorkRequestTx(ctx, tx, requestID)
	if err != nil {
		return domain.Request{}, err
	}
	if req.ProjectID != projectID {
		return domain.Request{}, domain.Conflict("request belongs to a different project")
	}
	if !req.HasSupportedProtocol() {
		return domain.Request{}, domain.Conflict("unsupported request protocol version")
	}
	if req.State == "rejected" || req.State == "closed_external" {
		return domain.Request{}, domain.Conflict("cannot enqueue rejected or externally closed request")
	}
	var existingID string
	err = tx.QueryRowContext(ctx, `SELECT m.id FROM merge_train_items m
		LEFT JOIN merge_train_revisions r ON r.item_id = m.id
		WHERE m.state!='cancelled' AND (m.current_request_id=? OR r.request_id=?)
		LIMIT 1`,
		requestID, requestID,
	).Scan(&existingID)
	if err == nil {
		return domain.Request{}, domain.Conflict("request is already enqueued on merge train")
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return domain.Request{}, err
	}
	return req, nil
}

func resolveMergeTrainSourcePathsTx(ctx context.Context, tx *sql.Tx, projectID, reqID, srcRoot, srcCommon string) (string, string, error) {
	if ws, found, err := loadRequestWorkspace(ctx, tx, reqID); err != nil {
		return "", "", err
	} else if found {
		if srcRoot == "" {
			srcRoot = ws.ProjectRoot
		}
		if srcCommon == "" {
			srcCommon = ws.RepoCommonDir
		}
	}
	if srcRoot == "" {
		if err := tx.QueryRowContext(ctx, "SELECT root_path FROM projects WHERE id=?", projectID).Scan(&srcRoot); err != nil {
			return "", "", err
		}
	}
	return srcRoot, srcCommon, nil
}

func verifyMergeTrainDepsForInsertTx(ctx context.Context, tx *sql.Tx, deps []string, repoQueueKey, targetBranch string) (bool, error) {
	allDepsMerged := true
	for _, depID := range deps {
		var depQueueKey, depBranch, depState string
		err := tx.QueryRowContext(ctx,
			"SELECT repo_queue_key,target_branch,state FROM merge_train_items WHERE id=?",
			depID,
		).Scan(&depQueueKey, &depBranch, &depState)
		if errors.Is(err, sql.ErrNoRows) {
			return false, domain.Conflict("dependency merge train item not found")
		}
		if err != nil {
			return false, err
		}
		if depQueueKey != repoQueueKey || depBranch != targetBranch {
			return false, domain.Conflict("dependency merge train item belongs to a different queue")
		}
		if depState == string(domain.MergeTrainStateCancelled) {
			return false, domain.Conflict("dependency merge train item is cancelled")
		}
		if depState != string(domain.MergeTrainStateMerged) {
			allDepsMerged = false
		}
	}
	return allDepsMerged, nil
}

func validateMergeTrainInsertPreconditionsTx(ctx context.Context, tx *sql.Tx, args insertMergeTrainItemArgs, req domain.Request) error {
	if req.State == "done" {
		ws, hasWS, wsErr := loadRequestWorkspace(ctx, tx, req.ID)
		if wsErr != nil {
			return wsErr
		}
		if hasWS && ws.State != RequestWorkspaceReady {
			return domain.Conflict("request workspace is not ready for merge train (" + string(ws.State) + ")")
		}
	}
	if args.deliveryUnitID != "" {
		var existingUnitItem string
		uErr := tx.QueryRowContext(ctx,
			"SELECT id FROM merge_train_items WHERE delivery_unit_id=? AND state!='cancelled' LIMIT 1",
			args.deliveryUnitID,
		).Scan(&existingUnitItem)
		if uErr == nil {
			return domain.Conflict("delivery unit already has a non-cancelled merge train item")
		}
		if !errors.Is(uErr, sql.ErrNoRows) {
			return uErr
		}
	}
	if len(args.dependsOn) > 0 && req.State == "todo" {
		if _, hasWS, wsErr := loadRequestWorkspace(ctx, tx, req.ID); wsErr != nil {
			return wsErr
		} else if hasWS {
			return domain.Conflict("cannot enqueue dependent todo request that already has a pinned workspace")
		}
		if hasCont, cErr := hasTable(ctx, tx, "request_continuations"); cErr != nil {
			return cErr
		} else if hasCont {
			var contCnt int
			if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM request_continuations WHERE request_id=?", req.ID).Scan(&contCnt); err != nil {
				return err
			}
			if contCnt > 0 {
				return domain.Conflict("cannot enqueue todo continuation request with merge train dependencies; continuation base is pinned to its parent")
			}
		}
	}
	return nil
}

func insertMergeTrainItemTx(ctx context.Context, tx *sql.Tx, args insertMergeTrainItemArgs) (string, error) {
	req, err := validateEnqueueRequestTx(ctx, tx, args.projectID, args.requestID)
	if err != nil {
		return "", err
	}
	reviewRequired, err := effectiveRequestReviewRequiredTx(ctx, tx, req)
	if err != nil {
		return "", err
	}
	if args.extraReviewRequired {
		reviewRequired = true
	}
	srcRoot, srcCommon, err := resolveMergeTrainSourcePathsTx(ctx, tx, args.projectID, req.ID, args.sourceProjectRoot, args.sourceRepoCommonDir)
	if err != nil {
		return "", err
	}
	allDepsMerged, err := verifyMergeTrainDepsForInsertTx(ctx, tx, args.dependsOn, args.repoQueueKey, args.targetBranch)
	if err != nil {
		return "", err
	}
	if err := validateMergeTrainInsertPreconditionsTx(ctx, tx, args, req); err != nil {
		return "", err
	}
	depsJSON, err := json.Marshal(args.dependsOn)
	if err != nil {
		return "", err
	}
	state, waitReason, waitStarted := initialMergeTrainItemState(req, allDepsMerged, args.now)
	itemID := uuid.NewV4().String()
	sourceRev := ""
	if req.State == "done" && req.Result != nil {
		sourceRev = req.Result.Revision
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO merge_train_items(
		id,project_id,repo_queue_key,source_project_root,source_repo_common_dir,
		target_branch,delivery_group_id,delivery_unit_id,
		initial_request_id,current_request_id,revision_seq,approval_version,
		depends_on_json,plan_final_check_profile,review_required,
		state,wait_reason,block_reason,stale_reason,delivery_branch,
		source_request_revision,queue_wait_started_at,version,enqueued_at,created_at,updated_at
	) VALUES(?,?,?,?,?,?,?,?,?,?,1,?,?,?,?,?,'','',?,?,?, ?,1,?,?,?)`,
		itemID, args.projectID, args.repoQueueKey, srcRoot, srcCommon,
		args.targetBranch, nullable(args.deliveryGroupID), nullable(args.deliveryUnitID),
		req.ID, req.ID, args.approvalVersion,
		string(depsJSON), args.planFinalCheckProfile, boolToInt(reviewRequired),
		string(state), waitReason, domain.MergeTrainBranchName(itemID),
		sourceRev, nullable(waitStarted), args.now, args.now, args.now,
	); err != nil {
		return "", err
	}
	if _, err := tx.ExecContext(ctx,
		"INSERT INTO merge_train_revisions(item_id,request_id,revision_seq,attached_at) VALUES(?,?,1,?)",
		itemID, req.ID, args.now,
	); err != nil {
		return "", err
	}
	return itemID, nil
}

func initialMergeTrainItemState(req domain.Request, allDepsMerged bool, now string) (domain.MergeTrainItemState, string, string) {
	if !allDepsMerged {
		return domain.MergeTrainStateWaitingDependency, domain.MergeTrainReasonWaitingDependency, ""
	}
	if req.State == "done" && req.Result != nil && validRevision(req.Result.Revision) {
		return domain.MergeTrainStateQueued, "", now
	}
	return domain.MergeTrainStateWaitingRequest, domain.MergeTrainReasonWaitingRequest, ""
}

func effectiveRequestReviewRequiredTx(ctx context.Context, tx *sql.Tx, req domain.Request) (bool, error) {
	if req.ReviewRequired {
		return true, nil
	}
	var reqRev int
	var mode string
	err := tx.QueryRowContext(ctx, `SELECT coalesce(r.review_required,0), coalesce(p.review_mode,'coordinator')
		FROM work_requests r JOIN projects p ON p.id=r.project_id WHERE r.id=?`, req.ID).Scan(&reqRev, &mode)
	if err != nil {
		return false, err
	}
	return reqRev == 1 || mode == string(domain.ReviewModeRevmux), nil
}

func effectiveMergeTrainReviewRequiredTx(ctx context.Context, tx *sql.Tx, itemID string, currentReq domain.Request, latched bool) (bool, error) {
	if latched {
		return true, nil
	}
	_, _, contribIDs, err := resolveMergeTrainContinuationRangeTx(ctx, tx, itemID, currentReq.ID)
	if err != nil {
		return false, err
	}
	for _, rid := range contribIDs {
		req := currentReq
		if rid != currentReq.ID {
			req, err = loadWorkRequestTx(ctx, tx, rid)
			if err != nil {
				return false, err
			}
		}
		needed, err := effectiveRequestReviewRequiredTx(ctx, tx, req)
		if err != nil || needed {
			return needed, err
		}
	}
	return false, nil
}

func isClosedMRAwaitingDecision(item domain.MergeTrainItem) bool {
	if item.MRState == domain.MergeTrainMRStateClosed && item.StaleReason != domain.MergeTrainReasonMRReopened {
		return true
	}
	return item.State == domain.MergeTrainStateNeedsDecision && item.BlockReason == domain.MergeTrainReasonMRClosedUnmerged
}

func validateAttachFixRequestTx(ctx context.Context, tx *sql.Tx, item domain.MergeTrainItem, reqID string) (domain.Request, error) {
	if item.State.IsTerminal() || item.State.IsActiveExecution() || item.State == domain.MergeTrainStateReconcileRequired {
		return domain.Request{}, domain.Conflict("cannot attach fix while item is " + string(item.State))
	}
	if isClosedMRAwaitingDecision(item) {
		return domain.Request{}, domain.Conflict("cannot attach fix while closed MR awaits owner decision (decide reopen_mr or cancel first)")
	}
	if item.MRState == domain.MergeTrainMRStateMerged {
		return domain.Request{}, domain.Conflict("cannot attach fix while observed merged MR awaits reconciliation or cancellation")
	}
	if item.CurrentRequestID == reqID {
		return domain.Request{}, domain.Conflict("request is already the current revision of this merge train item")
	}
	req, err := loadWorkRequestTx(ctx, tx, reqID)
	if err != nil {
		return domain.Request{}, err
	}
	if req.ProjectID != item.ProjectID {
		return domain.Request{}, domain.Conflict("replacement request belongs to a different project")
	}
	if req.State != "done" || req.Result == nil || !validRevision(req.Result.Revision) {
		return domain.Request{}, domain.Conflict("replacement request must be closed locally (done) with a verified revision")
	}
	var prevSeq int
	err = tx.QueryRowContext(ctx,
		"SELECT revision_seq FROM merge_train_revisions WHERE item_id=? AND request_id=? LIMIT 1",
		item.ID, reqID,
	).Scan(&prevSeq)
	if err == nil {
		return domain.Request{}, domain.Conflict("request was already attached to this merge train item")
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return domain.Request{}, err
	}
	ws, hasWS, err := loadRequestWorkspace(ctx, tx, req.ID)
	if err != nil {
		return domain.Request{}, err
	}
	if hasWS && ws.State != RequestWorkspaceReady {
		return domain.Request{}, domain.Conflict("replacement request workspace is not ready (" + string(ws.State) + ")")
	}
	var otherID string
	err = tx.QueryRowContext(ctx, `SELECT m.id FROM merge_train_items m
		LEFT JOIN merge_train_revisions r ON r.item_id = m.id
		WHERE m.state!='cancelled' AND m.id!=? AND (m.current_request_id=? OR r.request_id=?)
		LIMIT 1`,
		item.ID, reqID, reqID,
	).Scan(&otherID)
	if err == nil {
		return domain.Request{}, domain.Conflict("replacement request is already bound to another merge train item")
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return domain.Request{}, err
	}
	return req, nil
}

// AttachMergeTrainFix attaches a newly closed fix/follow-up Request to an
// existing merge train item, keeping the same MR identity while invalidating
// all prior check/review/CI verdicts.
func (s *Store) AttachMergeTrainFix(ctx context.Context, itemID, key string, in AttachMergeTrainFixInput) (Result, error) {
	if err := domain.AuthorizeMergeTrainActor(in.Actor); err != nil {
		return Result{}, err
	}
	if !observerUUID(itemID) || !observerUUID(key) || !observerUUID(in.RequestID) || in.ExpectedVersion < 1 {
		return Result{}, domain.Invalid("canonical item, request, idempotency UUIDs and positive expected_version required")
	}
	m := Mutation{
		Key:    key,
		Method: mergeTrainActionMethod,
		Path:   "/acp/v1/merge-train/items/" + itemID + "/attach-fix",
		Hash: HashDeliveryGroupPayload(struct {
			ItemID          string `json:"item_id"`
			ExpectedVersion int64  `json:"expected_version"`
			RequestID       string `json:"request_id"`
		}{itemID, in.ExpectedVersion, in.RequestID}),
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = tx.Rollback() }()
	if replay, ok, err := lookupMutationReceiptTx(ctx, tx, m); err != nil || ok {
		if err != nil {
			return Result{}, err
		}
		return replay, tx.Commit()
	}
	item, err := loadEditableMergeTrainItemTx(ctx, tx, itemID, in.ExpectedVersion)
	if err != nil {
		return Result{}, err
	}
	req, err := validateAttachFixRequestTx(ctx, tx, item, in.RequestID)
	if err != nil {
		return Result{}, err
	}
	if err := applyAttachMergeTrainFixTx(ctx, tx, item, req, s.acpNow().Format(time.RFC3339Nano)); err != nil {
		return Result{}, err
	}
	detail, err := loadMergeTrainItemDetailTx(ctx, tx, itemID, in.RuntimeExternalDeliveryEnabled)
	if err != nil {
		return Result{}, err
	}
	return commitMergeTrainReceiptTx(ctx, tx, m, 200, detail)
}

func loadEditableMergeTrainItemTx(ctx context.Context, tx *sql.Tx, itemID string, expectedVersion int64) (domain.MergeTrainItem, error) {
	item, err := loadRawMergeTrainItemTx(ctx, tx, itemID)
	if err != nil {
		return domain.MergeTrainItem{}, err
	}
	if err := writableProjectTx(ctx, tx, item.ProjectID); err != nil {
		return domain.MergeTrainItem{}, err
	}
	if err := domain.CheckVersion(expectedVersion, item.Version); err != nil {
		return domain.MergeTrainItem{}, err
	}
	return item, nil
}

func applyAttachMergeTrainFixTx(ctx context.Context, tx *sql.Tx, item domain.MergeTrainItem, req domain.Request, now string) error {
	reqRevReq, err := effectiveRequestReviewRequiredTx(ctx, tx, req)
	if err != nil {
		return err
	}
	depsMerged, err := areMergeTrainDepsMergedTx(ctx, tx, item.DependsOn)
	if err != nil {
		return err
	}
	nextState, nextWait, waitStarted := initialMergeTrainItemState(req, depsMerged, now)
	nextCIStatus := ""
	if item.CIStatus != domain.MergeTrainCINone {
		nextCIStatus = string(domain.MergeTrainCIStale)
	}
	nextRevSeq := item.RevisionSeq + 1
	nextStale := domain.MergeTrainReasonHeadChanged
	if item.StaleReason == domain.MergeTrainReasonMRReopened {
		nextStale = domain.MergeTrainReasonMRReopened
	}
	if _, err := tx.ExecContext(ctx, `UPDATE merge_train_items
		SET current_request_id=?, revision_seq=?, review_required=?,
		    state=?, wait_reason=?, block_reason='', stale_reason=?,
		    source_request_revision=?,
		    checks_passed=0, checks_summary='', review_passed=0, review_ref='',
		    epic_check_passed=0, epic_check_summary='', epic_review_passed=0, epic_review_ref='',
		    ci_status=?, ci_base_revision='', ci_head_revision='', ci_summary='',
		    ci_started_at=NULL, queue_wait_started_at=?,
		    version=version+1, updated_at=?
		WHERE id=? AND version=?`,
		req.ID, nextRevSeq, boolToInt(item.ReviewRequired || reqRevReq),
		string(nextState), nextWait, nextStale,
		req.Result.Revision, nextCIStatus, nullable(waitStarted), now,
		item.ID, item.Version,
	); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx,
		"INSERT INTO merge_train_revisions(item_id,request_id,revision_seq,attached_at) VALUES(?,?,?,?)",
		item.ID, req.ID, nextRevSeq, now,
	)
	return err
}

func reopenMergeTrainItemMRTx(ctx context.Context, tx *sql.Tx, item domain.MergeTrainItem, now string) error {
	if item.State != domain.MergeTrainStateNeedsDecision {
		return domain.Conflict("reopen_mr requires item in needs_decision state")
	}
	if item.MRState == domain.MergeTrainMRStateMerged {
		return domain.Conflict("cannot reopen_mr for an already-merged MR; reconcile or cancel instead")
	}
	req, err := loadWorkRequestTx(ctx, tx, item.CurrentRequestID)
	if err != nil {
		return err
	}
	depsMerged, err := areMergeTrainDepsMergedTx(ctx, tx, item.DependsOn)
	if err != nil {
		return err
	}
	nextState, nextWait, waitStarted := initialMergeTrainItemState(req, depsMerged, now)
	_, err = tx.ExecContext(ctx, `UPDATE merge_train_items
		SET state=?, wait_reason=?, block_reason='', stale_reason=?,
		    ci_status='', ci_base_revision='', ci_head_revision='', ci_summary='', ci_started_at=NULL,
		    checks_passed=0, checks_summary='', review_passed=0, review_ref='',
		    epic_check_passed=0, epic_check_summary='', epic_review_passed=0, epic_review_ref='',
		    queue_wait_started_at=?, version=version+1, updated_at=?
		WHERE id=? AND version=?`,
		string(nextState), nextWait, domain.MergeTrainReasonMRReopened, nullable(waitStarted), now, item.ID, item.Version,
	)
	return err
}

// DecideMergeTrainItem applies an explicit owner decision on an item needing a
// decision (reopen_mr after closed-unmerged MR, or cancel).
func (s *Store) DecideMergeTrainItem(ctx context.Context, itemID, key string, in DecideMergeTrainItemInput) (Result, error) {
	if err := domain.AuthorizeMergeTrainActor(in.Actor); err != nil {
		return Result{}, err
	}
	reason := strings.TrimSpace(in.Reason)
	if !observerUUID(itemID) || !observerUUID(key) || in.ExpectedVersion < 1 || !domain.ValidMergeTrainDecisionAction(in.Action) || reason == "" || len(reason) > 1024 {
		return Result{}, domain.Invalid("canonical item, idempotency UUID, expected_version, action, and reason required")
	}
	m := Mutation{
		Key:    key,
		Method: mergeTrainActionMethod,
		Path:   "/acp/v1/merge-train/items/" + itemID + "/decide",
		Hash: HashDeliveryGroupPayload(struct {
			ItemID          string                          `json:"item_id"`
			ExpectedVersion int64                           `json:"expected_version"`
			Action          domain.MergeTrainDecisionAction `json:"action"`
			Reason          string                          `json:"reason"`
		}{itemID, in.ExpectedVersion, in.Action, reason}),
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = tx.Rollback() }()
	if replay, ok, err := lookupMutationReceiptTx(ctx, tx, m); err != nil || ok {
		if err != nil {
			return Result{}, err
		}
		return replay, tx.Commit()
	}
	item, err := loadEditableMergeTrainItemTx(ctx, tx, itemID, in.ExpectedVersion)
	if err != nil {
		return Result{}, err
	}
	now := s.acpNow().Format(time.RFC3339Nano)
	if in.Action == domain.MergeTrainDecisionReopenMR {
		err = reopenMergeTrainItemMRTx(ctx, tx, item, now)
	} else {
		err = cancelMergeTrainItemTx(ctx, tx, item, now)
	}
	if err != nil {
		return Result{}, err
	}
	detail, err := loadMergeTrainItemDetailTx(ctx, tx, itemID, in.RuntimeExternalDeliveryEnabled)
	if err != nil {
		return Result{}, err
	}
	return commitMergeTrainReceiptTx(ctx, tx, m, 200, detail)
}

// CancelMergeTrainItem cancels a non-terminal merge train item.
func (s *Store) CancelMergeTrainItem(ctx context.Context, itemID, key string, in CancelMergeTrainItemInput) (Result, error) {
	if err := domain.AuthorizeMergeTrainActor(in.Actor); err != nil {
		return Result{}, err
	}
	if !observerUUID(itemID) || !observerUUID(key) {
		return Result{}, domain.Invalid("canonical item and idempotency UUIDs required")
	}
	if in.ExpectedVersion < 1 {
		return Result{}, domain.Invalid("positive expected_version required")
	}
	reason := strings.TrimSpace(in.Reason)
	if reason == "" || len(reason) > 1024 {
		return Result{}, domain.Invalid("non-empty reason up to 1024 bytes required")
	}
	m := Mutation{
		Key:    key,
		Method: mergeTrainActionMethod,
		Path:   "/acp/v1/merge-train/items/" + itemID + "/cancel",
		Hash: HashDeliveryGroupPayload(struct {
			ItemID          string `json:"item_id"`
			ExpectedVersion int64  `json:"expected_version"`
			Reason          string `json:"reason"`
		}{itemID, in.ExpectedVersion, reason}),
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = tx.Rollback() }()
	if replay, ok, err := lookupMutationReceiptTx(ctx, tx, m); err != nil || ok {
		if err != nil {
			return Result{}, err
		}
		return replay, tx.Commit()
	}
	item, err := loadRawMergeTrainItemTx(ctx, tx, itemID)
	if err != nil {
		return Result{}, err
	}
	if err := writableProjectTx(ctx, tx, item.ProjectID); err != nil {
		return Result{}, err
	}
	if err := domain.CheckVersion(in.ExpectedVersion, item.Version); err != nil {
		return Result{}, err
	}
	now := s.acpNow().Format(time.RFC3339Nano)
	if err := cancelMergeTrainItemTx(ctx, tx, item, now); err != nil {
		return Result{}, err
	}
	detail, err := loadMergeTrainItemDetailTx(ctx, tx, itemID, in.RuntimeExternalDeliveryEnabled)
	if err != nil {
		return Result{}, err
	}
	return commitMergeTrainReceiptTx(ctx, tx, m, 200, detail)
}

func cancelMergeTrainItemTx(ctx context.Context, tx *sql.Tx, item domain.MergeTrainItem, now string) error {
	if item.State.IsTerminal() {
		return domain.Conflict("merge train item is already terminal (" + string(item.State) + ")")
	}
	if item.State.IsActiveExecution() || item.State == domain.MergeTrainStateReconcileRequired {
		return domain.Conflict("cannot cancel merge train item while execution or reconciliation is pending (" + string(item.State) + ")")
	}
	var openIntents int
	if err := tx.QueryRowContext(ctx,
		"SELECT count(*) FROM merge_train_intents WHERE item_id=? AND state IN ('in_progress','unknown')",
		item.ID,
	).Scan(&openIntents); err != nil {
		return err
	}
	if openIntents > 0 {
		return domain.Conflict("cannot cancel merge train item while external intent is in progress or unknown; reconcile first")
	}
	if _, err := tx.ExecContext(ctx, `UPDATE merge_train_items
		SET state=?, wait_reason='', block_reason=?, queue_wait_started_at=NULL, ci_started_at=NULL,
		    version=version+1, updated_at=?
		WHERE id=? AND version=?`,
		string(domain.MergeTrainStateCancelled), domain.MergeTrainReasonOwnerCancelled, now, item.ID, item.Version,
	); err != nil {
		return err
	}
	return reconcileGroupFinalCandidateTx(ctx, tx, item.DeliveryGroupID, now)
}

// BumpMergeTrainApproval updates approval_version (criteria/approval changed),
// invalidating any previous verification/CI verdict and returning the item to
// queued for fresh assembly and verification.
func (s *Store) BumpMergeTrainApproval(ctx context.Context, itemID, key string, in BumpMergeTrainApprovalInput) (Result, error) {
	if err := domain.AuthorizeMergeTrainActor(in.Actor); err != nil {
		return Result{}, err
	}
	if !observerUUID(itemID) || !observerUUID(key) || in.ExpectedVersion < 1 || in.ApprovalVersion < 1 {
		return Result{}, domain.Invalid("canonical item, idempotency UUID, positive expected_version and approval_version required")
	}
	m := Mutation{
		Key:    key,
		Method: mergeTrainApprovalMethod,
		Path:   "/acp/v1/merge-train/items/" + itemID + "/approval",
		Hash: HashDeliveryGroupPayload(struct {
			ItemID          string `json:"item_id"`
			ExpectedVersion int64  `json:"expected_version"`
			ApprovalVersion int64  `json:"approval_version"`
			Reason          string `json:"reason"`
		}{itemID, in.ExpectedVersion, in.ApprovalVersion, strings.TrimSpace(in.Reason)}),
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = tx.Rollback() }()
	if replay, ok, err := lookupMutationReceiptTx(ctx, tx, m); err != nil || ok {
		if err != nil {
			return Result{}, err
		}
		return replay, tx.Commit()
	}
	item, err := loadEditableMergeTrainItemTx(ctx, tx, itemID, in.ExpectedVersion)
	if err != nil {
		return Result{}, err
	}
	if err := applyBumpMergeTrainApprovalTx(ctx, tx, item, in.ApprovalVersion, s.acpNow().Format(time.RFC3339Nano)); err != nil {
		return Result{}, err
	}
	detail, err := loadMergeTrainItemDetailTx(ctx, tx, itemID, in.RuntimeExternalDeliveryEnabled)
	if err != nil {
		return Result{}, err
	}
	return commitMergeTrainReceiptTx(ctx, tx, m, 200, detail)
}

func applyBumpMergeTrainApprovalTx(ctx context.Context, tx *sql.Tx, item domain.MergeTrainItem, approvalVersion int64, now string) error {
	if item.State.IsTerminal() || item.State.IsActiveExecution() || item.State == domain.MergeTrainStateReconcileRequired {
		return domain.Conflict("cannot change approval_version while item is " + string(item.State))
	}
	if isClosedMRAwaitingDecision(item) {
		return domain.Conflict("cannot change approval_version while closed MR awaits owner decision (decide reopen_mr or cancel first)")
	}
	if item.MRState == domain.MergeTrainMRStateMerged {
		return domain.Conflict("cannot change approval_version while observed merged MR awaits reconciliation or cancellation")
	}
	if approvalVersion <= item.ApprovalVersion {
		return domain.Conflict("new approval_version must be strictly greater than current approval_version")
	}
	req, err := loadWorkRequestTx(ctx, tx, item.CurrentRequestID)
	if err != nil {
		return err
	}
	depsMerged, err := areMergeTrainDepsMergedTx(ctx, tx, item.DependsOn)
	if err != nil {
		return err
	}
	nextState, nextWait, waitStarted := initialMergeTrainItemState(req, depsMerged, now)
	nextCI := ""
	if item.CIStatus != domain.MergeTrainCINone {
		nextCI = string(domain.MergeTrainCIStale)
	}
	nextStale := domain.MergeTrainReasonCriteriaChanged
	if item.StaleReason == domain.MergeTrainReasonMRReopened {
		nextStale = domain.MergeTrainReasonMRReopened
	}
	_, err = tx.ExecContext(ctx, `UPDATE merge_train_items
		SET approval_version=?, state=?, wait_reason=?, block_reason='', stale_reason=?,
		    checks_passed=0, checks_summary='', review_passed=0, review_ref='',
		    epic_check_passed=0, epic_check_summary='', epic_review_passed=0, epic_review_ref='',
		    ci_status=?, ci_base_revision='', ci_head_revision='', ci_summary='', ci_started_at=NULL,
		    queue_wait_started_at=?, version=version+1, updated_at=?
		WHERE id=? AND version=?`,
		approvalVersion, string(nextState), nextWait, nextStale,
		nextCI, nullable(waitStarted), now, item.ID, item.Version,
	)
	return err
}

// syncMergeTrainOnRequestClosedTx promotes any waiting_request merge train item
// linked to requestID once the request closes locally (done) with a verified SHA.
func syncMergeTrainOnRequestClosedTx(ctx context.Context, tx *sql.Tx, requestID, revision, now string) error {
	hasMT, err := hasTable(ctx, tx, "merge_train_items")
	if err != nil || !hasMT {
		return err
	}
	var itemID, depsJSON, state string
	var curRevReq int
	err = tx.QueryRowContext(ctx,
		"SELECT id, depends_on_json, state, review_required FROM merge_train_items WHERE current_request_id=? AND state!='cancelled' LIMIT 1",
		requestID,
	).Scan(&itemID, &depsJSON, &state, &curRevReq)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	req, reqErr := loadWorkRequestTx(ctx, tx, requestID)
	if reqErr != nil {
		return reqErr
	}
	effRevReq, revErr := effectiveRequestReviewRequiredTx(ctx, tx, req)
	if revErr != nil {
		return revErr
	}
	nextRevReq := curRevReq == 1 || effRevReq
	if state != string(domain.MergeTrainStateWaitingRequest) && state != string(domain.MergeTrainStateWaitingDependency) {
		_, err = tx.ExecContext(ctx,
			"UPDATE merge_train_items SET source_request_revision=?, review_required=?, updated_at=? WHERE id=?",
			revision, boolToInt(nextRevReq), now, itemID,
		)
		return err
	}
	var deps []string
	if err := json.Unmarshal([]byte(depsJSON), &deps); err != nil {
		return err
	}
	depsMerged, err := areMergeTrainDepsMergedTx(ctx, tx, deps)
	if err != nil {
		return err
	}
	nextState := domain.MergeTrainStateQueued
	nextWait := ""
	waitStarted := now
	if !depsMerged {
		nextState = domain.MergeTrainStateWaitingDependency
		nextWait = domain.MergeTrainReasonWaitingDependency
		waitStarted = ""
	}
	_, err = tx.ExecContext(ctx, `UPDATE merge_train_items
		SET state=?, wait_reason=?, source_request_revision=?, review_required=?, queue_wait_started_at=?,
		    version=version+1, updated_at=?
		WHERE id=?`,
		string(nextState), nextWait, revision, boolToInt(nextRevReq), nullable(waitStarted), now, itemID,
	)
	return err
}

// hasUnmergedMergeTrainDependenciesTx reports whether requestID is linked to an
// active merge train item that still has at least one unmerged predecessor.
func hasUnmergedMergeTrainDependenciesTx(ctx context.Context, tx *sql.Tx, requestID string) (bool, error) {
	hasMT, err := hasTable(ctx, tx, "merge_train_items")
	if err != nil || !hasMT {
		return false, err
	}
	var count int
	err = tx.QueryRowContext(ctx, `SELECT count(*)
		FROM merge_train_items mti
		JOIN json_each(mti.depends_on_json) dep
		JOIN merge_train_items dep_item ON dep_item.id = dep.value
		WHERE mti.current_request_id=? AND mti.state!='cancelled' AND dep_item.state!='merged'`,
		requestID,
	).Scan(&count)
	return count > 0, err
}

func areMergeTrainDepsMergedTx(ctx context.Context, tx *sql.Tx, deps []string) (bool, error) {
	for _, depID := range deps {
		var st string
		err := tx.QueryRowContext(ctx, "SELECT state FROM merge_train_items WHERE id=?", depID).Scan(&st)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if st != string(domain.MergeTrainStateMerged) {
			return false, nil
		}
	}
	return true, nil
}

// MergeTrainQueueView returns the privacy-safe read projection of one or all
// merge train queues with positions, dependencies, timings, and plan progress.
func (s *Store) MergeTrainQueueView(ctx context.Context, q MergeTrainQueueQuery) (domain.MergeTrainQueueView, error) {
	if q.ProjectID != "" && !observerUUID(q.ProjectID) {
		return domain.MergeTrainQueueView{}, domain.Invalid("canonical project UUID required")
	}
	if q.TargetBranch != "" && !domain.ValidDeliveryBranchName(q.TargetBranch) {
		return domain.MergeTrainQueueView{}, domain.Invalid("invalid target_branch")
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return domain.MergeTrainQueueView{}, err
	}
	defer func() { _ = tx.Rollback() }()
	now := s.acpNow()
	items, err := listMergeTrainItemsTx(ctx, tx, q, now)
	if err != nil {
		return domain.MergeTrainQueueView{}, err
	}
	plans := []domain.MergeTrainPlanProgress{}
	seenGroups := make(map[string]bool)
	frozenBy := ""
	for _, it := range items {
		if frozenBy == "" && it.QueueFrozenByItemID != "" {
			frozenBy = it.QueueFrozenByItemID
		}
		if it.DeliveryGroupID != "" && !seenGroups[it.DeliveryGroupID] {
			seenGroups[it.DeliveryGroupID] = true
			pp, err := computeMergeTrainPlanProgressTx(ctx, tx, it.DeliveryGroupID)
			if err != nil {
				return domain.MergeTrainQueueView{}, err
			}
			plans = append(plans, pp)
		}
	}
	view := domain.MergeTrainQueueView{
		AsOf:                           now.Format(time.RFC3339Nano),
		ProjectID:                      q.ProjectID,
		RepoQueueKey:                   q.RepoQueueKey,
		TargetBranch:                   q.TargetBranch,
		RuntimeExternalDeliveryEnabled: q.RuntimeExternalDeliveryEnabled,
		RuntimeDeliveryScope:           domain.RuntimeDeliveryScopeLocal,
		FrozenByItemID:                 frozenBy,
		Items:                          items,
		Plans:                          plans,
	}
	if q.RuntimeExternalDeliveryEnabled {
		view.RuntimeDeliveryScope = "external_merge_train"
	}
	return view, tx.Commit()
}

// MergeTrainItemDetail loads full inspection details for one merge train item.
func (s *Store) MergeTrainItemDetail(ctx context.Context, itemID string, externalEnabled bool) (domain.MergeTrainItemDetail, error) {
	if !observerUUID(itemID) {
		return domain.MergeTrainItemDetail{}, domain.Invalid("canonical merge train item UUID required")
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return domain.MergeTrainItemDetail{}, err
	}
	defer func() { _ = tx.Rollback() }()
	detail, err := loadMergeTrainItemDetailTx(ctx, tx, itemID, externalEnabled)
	if err != nil {
		return domain.MergeTrainItemDetail{}, err
	}
	return detail, tx.Commit()
}

// MergeTrainItemSource loads internal repo paths and request provenance for
// daemon-side Git assembly, verification, and delivery.
func (s *Store) MergeTrainItemSource(ctx context.Context, itemID string, externalEnabled bool) (MergeTrainItemSource, error) {
	if !observerUUID(itemID) {
		return MergeTrainItemSource{}, domain.Invalid("canonical merge train item UUID required")
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return MergeTrainItemSource{}, err
	}
	defer func() { _ = tx.Rollback() }()
	src, err := loadMergeTrainItemSourceTx(ctx, tx, itemID, externalEnabled)
	if err != nil {
		return MergeTrainItemSource{}, err
	}
	return src, tx.Commit()
}

func loadMergeTrainItemSourceTx(ctx context.Context, tx *sql.Tx, itemID string, externalEnabled bool) (MergeTrainItemSource, error) {
	detail, err := loadMergeTrainItemDetailTx(ctx, tx, itemID, externalEnabled)
	if err != nil {
		return MergeTrainItemSource{}, err
	}
	var srcRoot, srcCommon, curProjectRoot string
	if err := tx.QueryRowContext(ctx,
		`SELECT m.source_project_root, m.source_repo_common_dir, p.root_path
		 FROM merge_train_items m JOIN projects p ON p.id=m.project_id
		 WHERE m.id=?`,
		itemID,
	).Scan(&srcRoot, &srcCommon, &curProjectRoot); err != nil {
		return MergeTrainItemSource{}, err
	}
	req, err := loadWorkRequestTx(ctx, tx, detail.Item.CurrentRequestID)
	if err != nil {
		return MergeTrainItemSource{}, err
	}
	ws, hasWS, err := loadRequestWorkspace(ctx, tx, req.ID)
	if err != nil {
		return MergeTrainItemSource{}, err
	}
	// If the attached fix is a follow-up continuation of an earlier revision in
	// this merge train item, expand the assembly base to the earliest attached
	// continuation ancestor's base so the candidate includes the cumulative delta
	// (original task changes + follow-up fix), never only the follow-up delta.
	if hasWS {
		if rootBase, ok, _, cErr := resolveMergeTrainContinuationRangeTx(ctx, tx, itemID, req.ID); cErr != nil {
			return MergeTrainItemSource{}, cErr
		} else if ok && rootBase != "" {
			ws.BaseRevision = rootBase
		}
	}
	if srcRoot == "" && hasWS {
		srcRoot = ws.ProjectRoot
	}
	if srcCommon == "" && hasWS {
		srcCommon = ws.RepoCommonDir
	}
	resRev := ""
	var cards []domain.VerifiedCard
	if req.Result != nil {
		resRev = req.Result.Revision
		cards = append([]domain.VerifiedCard{}, req.Result.Cards...)
	}
	effPolicy, err := effectiveDeliveryPermissionsForMergeTrainItemTx(ctx, tx, detail.Item.ID, detail.Item.ProjectID, req.ID)
	if err != nil {
		return MergeTrainItemSource{}, err
	}
	reviewRequiredNow, err := effectiveMergeTrainReviewRequiredTx(ctx, tx, detail.Item.ID, req, detail.Item.ReviewRequired)
	if err != nil {
		return MergeTrainItemSource{}, err
	}
	groupAllowed, err := isMergeTrainGroupAllowedNowTx(ctx, tx, detail.Item.DeliveryGroupID)
	if err != nil {
		return MergeTrainItemSource{}, err
	}
	branchPublished, err := hasSucceededPublishIntentTx(ctx, tx, detail.Item.ID, detail.Item.CandidateGen, detail.Item.BaseRevision, detail.Item.AssembledRevision)
	if err != nil {
		return MergeTrainItemSource{}, err
	}
	lastPublishedHead, err := latestSucceededPublishHeadTx(ctx, tx, detail.Item.ID)
	if err != nil {
		return MergeTrainItemSource{}, err
	}
	return MergeTrainItemSource{
		Item:                            detail.Item,
		ProjectRoot:                     srcRoot,
		RepoCommonDir:                   srcCommon,
		RequestState:                    req.State,
		RequestResultRev:                resRev,
		RequestWorkspace:                ws,
		HasRequestWorkspace:             hasWS,
		RequestCards:                    cards,
		EffectivePolicy:                 effPolicy,
		GroupingPolicyAllowed:           groupAllowed,
		ProjectRootMatchesCurrent:       srcRoot == "" || srcRoot == curProjectRoot,
		ReviewRequiredNow:               reviewRequiredNow,
		CurrentCandidateBranchPublished: branchPublished,
		LastPublishedHeadRevision:       lastPublishedHead,
	}, nil
}

func effectiveDeliveryPermissionsForMergeTrainItemTx(ctx context.Context, tx *sql.Tx, itemID, projectID, currentReqID string) (domain.DeliveryPermissions, error) {
	_, _, contribIDs, err := resolveMergeTrainContinuationRangeTx(ctx, tx, itemID, currentReqID)
	if err != nil {
		return domain.DeliveryPermissions{}, err
	}
	eff := domain.DeliveryPermissions{
		PublishBranch:     true,
		CreatePullRequest: true,
		MergeTargetBranch: true,
	}
	for _, rid := range contribIDs {
		pol, err := loadRequestDeliveryPolicyTx(ctx, tx, rid, projectID)
		if err != nil {
			return domain.DeliveryPermissions{}, err
		}
		eff.PublishBranch = eff.PublishBranch && pol.Effective.PublishBranch
		eff.CreatePullRequest = eff.CreatePullRequest && pol.Effective.CreatePullRequest
		eff.MergeTargetBranch = eff.MergeTargetBranch && pol.Effective.MergeTargetBranch
	}
	return eff, nil
}

// ListDistinctMergeTrainQueues lists all (repo_queue_key, target_branch) queues
// that currently have non-terminal items.
func (s *Store) ListDistinctMergeTrainQueues(ctx context.Context) ([]MergeTrainQueueKey, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	hasMT, err := hasTable(ctx, tx, "merge_train_items")
	if err != nil || !hasMT {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT DISTINCT m.repo_queue_key, m.target_branch
		FROM merge_train_items m
		JOIN projects p ON p.id=m.project_id
		WHERE (p.archived=0 AND m.state NOT IN ('merged','cancelled'))
		   OR m.state IN ('assembling','verifying','publishing','merging')
		   OR EXISTS (SELECT 1 FROM merge_train_intents i WHERE i.item_id=m.id AND i.state='in_progress')
		ORDER BY m.repo_queue_key, m.target_branch`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var queues []MergeTrainQueueKey
	for rows.Next() {
		var k MergeTrainQueueKey
		if err := rows.Scan(&k.RepoQueueKey, &k.TargetBranch); err != nil {
			return nil, err
		}
		queues = append(queues, k)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return queues, tx.Commit()
}

// MergeTrainQueueKey identifies one sequential merge train partition.
type MergeTrainQueueKey struct {
	RepoQueueKey string
	TargetBranch string
}

// ListMergeTrainItemsByState returns non-terminal item IDs in a queue matching
// any of the provided states in FIFO order.
func (s *Store) ListMergeTrainItemsByState(ctx context.Context, repoQueueKey, targetBranch string, states ...domain.MergeTrainItemState) ([]string, error) {
	if len(states) == 0 {
		return nil, nil
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	placeholders := make([]string, len(states))
	args := make([]any, 0, 2+len(states))
	args = append(args, repoQueueKey, targetBranch)
	for i, st := range states {
		placeholders[i] = "?"
		args = append(args, string(st))
	}
	// #nosec G202 -- placeholders contains only "?" tokens bound via args.
	rows, err := tx.QueryContext(ctx,
		"SELECT m.id FROM merge_train_items m JOIN projects p ON p.id=m.project_id WHERE p.archived=0 AND m.repo_queue_key=? AND m.target_branch=? AND m.state IN ("+strings.Join(placeholders, ",")+") ORDER BY m.enqueued_at ASC, m.seq ASC",
		args...,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return ids, tx.Commit()
}

// loadMergeTrainKanbanSummariesTx loads compact KanbanMergeTrainSummary entries
// keyed by request_id for GET /v1/kanban/tasks.
func loadMergeTrainKanbanSummariesTx(ctx context.Context, tx *sql.Tx, requestIDs []string) (map[string]*domain.KanbanMergeTrainSummary, error) {
	if len(requestIDs) == 0 {
		return nil, nil
	}
	hasMT, err := hasTable(ctx, tx, "merge_train_items")
	if err != nil || !hasMT {
		return nil, err
	}
	out := make(map[string]*domain.KanbanMergeTrainSummary)
	now := time.Now().UTC()
	for start := 0; start < len(requestIDs); start += kanbanInChunkSize {
		end := min(start+kanbanInChunkSize, len(requestIDs))
		chunk := requestIDs[start:end]
		ph := make([]string, len(chunk))
		args := make([]any, len(chunk))
		for i, id := range chunk {
			ph[i] = "?"
			args[i] = id
		}
		// #nosec G202 -- ph contains only "?" tokens bound via args.
		rows, err := tx.QueryContext(ctx,
			"SELECT id FROM merge_train_items WHERE current_request_id IN ("+strings.Join(ph, ",")+") AND state!='cancelled' ORDER BY seq DESC",
			args...,
		)
		if err != nil {
			return nil, err
		}
		var itemIDs []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				_ = rows.Close()
				return nil, err
			}
			itemIDs = append(itemIDs, id)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		_ = rows.Close()
		for _, itemID := range itemIDs {
			it, err := loadEnrichedMergeTrainItemTx(ctx, tx, itemID, false, now)
			if err != nil {
				return nil, err
			}
			if _, exists := out[it.CurrentRequestID]; exists {
				continue
			}
			out[it.CurrentRequestID] = &domain.KanbanMergeTrainSummary{
				ItemID:         it.ID,
				State:          it.State,
				TargetBranch:   it.TargetBranch,
				QueuePosition:  it.QueuePosition,
				MRIID:          it.MRIID,
				MRURL:          it.MRURL,
				MRState:        it.MRState,
				WaitReason:     it.WaitReason,
				BlockReason:    it.BlockReason,
				BlockedByMRIID: it.BlockedByMRIID,
				BaseRevision:   it.BaseRevision,
				CIStatus:       it.CIStatus,
				MergedRevision: it.MergedRevision,
				Label:          domain.FormatMergeTrainBoardLabel(it),
			}
		}
	}
	return out, nil
}

func loadRawMergeTrainItemWithTimersTx(ctx context.Context, tx *sql.Tx, itemID string) (domain.MergeTrainItem, string, string, error) {
	row := tx.QueryRowContext(ctx, mergeTrainItemSelectSQL+" WHERE id=?", itemID)
	it, ws, cs, err := scanMergeTrainItemRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.MergeTrainItem{}, "", "", &domain.Error{Code: "not_found", Message: "merge train item not found"}
	}
	return it, ws, cs, err
}

func loadRawMergeTrainItemTx(ctx context.Context, tx *sql.Tx, itemID string) (domain.MergeTrainItem, error) {
	it, _, _, err := loadRawMergeTrainItemWithTimersTx(ctx, tx, itemID)
	return it, err
}

const mergeTrainItemSelectSQL = `SELECT
	seq, id, project_id, repo_queue_key, target_branch,
	coalesce(delivery_group_id,''), coalesce(delivery_unit_id,''),
	initial_request_id, current_request_id, revision_seq, approval_version,
	depends_on_json, plan_final_check_profile, review_required,
	state, wait_reason, block_reason, stale_reason, delivery_branch,
	candidate_gen, base_revision, source_request_revision, assembled_revision,
	checks_passed, checks_summary, review_passed, review_ref,
	epic_check_required, epic_check_passed, epic_check_summary, epic_review_passed, epic_review_ref,
	mr_id, mr_iid, mr_url, mr_state, mr_base_revision, mr_head_revision,
	ci_status, ci_base_revision, ci_head_revision, ci_summary,
	merged_revision, coalesce(merged_at,''),
	local_checks_ms, review_ms, ci_ms, queue_wait_ms,
	coalesce(queue_wait_started_at,''), coalesce(ci_started_at,''),
	version, enqueued_at, created_at, updated_at
FROM merge_train_items`

type mergeTrainScanner interface {
	Scan(dest ...any) error
}

func scanMergeTrainItemRow(sc mergeTrainScanner) (domain.MergeTrainItem, string, string, error) {
	var it domain.MergeTrainItem
	var depsJSON, state, mrState, ciStatus string
	var revReq, chkPass, revPass, epicReq, epicChkPass, epicRevPass int
	var waitStarted, ciStarted string
	err := sc.Scan(
		&it.Seq, &it.ID, &it.ProjectID, &it.RepoQueueKey, &it.TargetBranch,
		&it.DeliveryGroupID, &it.DeliveryUnitID,
		&it.InitialRequestID, &it.CurrentRequestID, &it.RevisionSeq, &it.ApprovalVersion,
		&depsJSON, &it.PlanFinalCheckProfile, &revReq,
		&state, &it.WaitReason, &it.BlockReason, &it.StaleReason, &it.DeliveryBranch,
		&it.CandidateGen, &it.BaseRevision, &it.SourceRequestRevision, &it.AssembledRevision,
		&chkPass, &it.ChecksSummary, &revPass, &it.ReviewRef,
		&epicReq, &epicChkPass, &it.EpicCheckSummary, &epicRevPass, &it.EpicReviewRef,
		&it.MRID, &it.MRIID, &it.MRURL, &mrState, &it.MRBaseRevision, &it.MRHeadRevision,
		&ciStatus, &it.CIBaseRevision, &it.CIHeadRevision, &it.CISummary,
		&it.MergedRevision, &it.MergedAt,
		&it.Timings.LocalChecksMS, &it.Timings.ReviewMS, &it.Timings.CIMS, &it.Timings.QueueWaitMS,
		&waitStarted, &ciStarted,
		&it.Version, &it.EnqueuedAt, &it.CreatedAt, &it.UpdatedAt,
	)
	if err != nil {
		return domain.MergeTrainItem{}, "", "", err
	}
	it.ReviewRequired = revReq == 1
	it.ChecksPassed = chkPass == 1
	it.ReviewPassed = revPass == 1
	it.EpicCheckRequired = epicReq == 1
	it.EpicCheckPassed = epicChkPass == 1
	it.EpicReviewPassed = epicRevPass == 1
	it.State = domain.MergeTrainItemState(state)
	it.MRState = domain.MergeTrainMRState(mrState)
	it.CIStatus = domain.MergeTrainCIStatus(ciStatus)
	if err := json.Unmarshal([]byte(depsJSON), &it.DependsOn); err != nil {
		return domain.MergeTrainItem{}, "", "", err
	}
	if it.DependsOn == nil {
		it.DependsOn = []string{}
	}
	return it, waitStarted, ciStarted, nil
}

func listMergeTrainItemsTx(ctx context.Context, tx *sql.Tx, q MergeTrainQueueQuery, now time.Time) ([]domain.MergeTrainItem, error) {
	where := []string{"1=1"}
	args := []any{}
	if q.ProjectID != "" {
		where = append(where, "project_id=?")
		args = append(args, q.ProjectID)
	}
	if q.RepoQueueKey != "" {
		where = append(where, "repo_queue_key=?")
		args = append(args, q.RepoQueueKey)
	}
	if q.TargetBranch != "" {
		where = append(where, "target_branch=?")
		args = append(args, q.TargetBranch)
	}
	rows, err := tx.QueryContext(ctx,
		mergeTrainItemSelectSQL+" WHERE "+strings.Join(where, " AND ")+" ORDER BY enqueued_at ASC, seq ASC",
		args...,
	)
	if err != nil {
		return nil, err
	}
	type rawRow struct {
		it          domain.MergeTrainItem
		waitStarted string
		ciStarted   string
	}
	var rawRows []rawRow
	for rows.Next() {
		it, ws, cs, err := scanMergeTrainItemRow(rows)
		if err != nil {
			_ = rows.Close()
			return nil, err
		}
		rawRows = append(rawRows, rawRow{it: it, waitStarted: ws, ciStarted: cs})
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()
	items := make([]domain.MergeTrainItem, 0, len(rawRows))
	for _, rr := range rawRows {
		enriched, err := enrichMergeTrainItemTx(ctx, tx, rr.it, rr.waitStarted, rr.ciStarted, q.RuntimeExternalDeliveryEnabled, now)
		if err != nil {
			return nil, err
		}
		items = append(items, enriched)
	}
	return items, nil
}

func loadEnrichedMergeTrainItemTx(ctx context.Context, tx *sql.Tx, itemID string, externalEnabled bool, now time.Time) (domain.MergeTrainItem, error) {
	row := tx.QueryRowContext(ctx, mergeTrainItemSelectSQL+" WHERE id=?", itemID)
	it, ws, cs, err := scanMergeTrainItemRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.MergeTrainItem{}, &domain.Error{Code: "not_found", Message: "merge train item not found"}
	}
	if err != nil {
		return domain.MergeTrainItem{}, err
	}
	return enrichMergeTrainItemTx(ctx, tx, it, ws, cs, externalEnabled, now)
}

func enrichMergeTrainItemTx(
	ctx context.Context,
	tx *sql.Tx,
	it domain.MergeTrainItem,
	waitStarted, ciStarted string,
	externalEnabled bool,
	now time.Time,
) (domain.MergeTrainItem, error) {
	eff, err := effectiveDeliveryPermissionsForMergeTrainItemTx(ctx, tx, it.ID, it.ProjectID, it.CurrentRequestID)
	if err != nil {
		return domain.MergeTrainItem{}, err
	}
	it.EffectivePermissions = eff
	it.RuntimeExternalDeliveryEnabled = externalEnabled
	it.RuntimeDeliveryScope = domain.RuntimeDeliveryScopeLocal
	if externalEnabled {
		it.RuntimeDeliveryScope = "external_merge_train"
	}
	// Live elapsed queue wait and CI time.
	if waitStarted != "" && !it.State.IsTerminal() {
		if ts, err := time.Parse(time.RFC3339Nano, waitStarted); err == nil && now.After(ts) {
			it.Timings.QueueWaitMS += now.Sub(ts).Milliseconds()
		}
	}
	if ciStarted != "" && it.State == domain.MergeTrainStateMROpenCIPending {
		if ts, err := time.Parse(time.RFC3339Nano, ciStarted); err == nil && now.After(ts) {
			it.Timings.CIMS += now.Sub(ts).Milliseconds()
		}
	}
	// Development duration across all requests attached to this item.
	devMS, err := computeMergeTrainDevDurationTx(ctx, tx, it.ID, now)
	if err != nil {
		return domain.MergeTrainItem{}, err
	}
	it.Timings.DevMS = devMS

	// Queue position among non-terminal items in the same (repo_queue_key, target_branch).
	if !it.State.IsTerminal() {
		var pos int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM merge_train_items
			WHERE repo_queue_key=? AND target_branch=? AND state NOT IN ('merged','cancelled')
			  AND (enqueued_at < ? OR (enqueued_at = ? AND seq <= ?))`,
			it.RepoQueueKey, it.TargetBranch, it.EnqueuedAt, it.EnqueuedAt, it.Seq,
		).Scan(&pos); err != nil {
			return domain.MergeTrainItem{}, err
		}
		it.QueuePosition = pos
	}
	// Blocking predecessor info.
	for _, depID := range it.DependsOn {
		var depState, depMRIID string
		err := tx.QueryRowContext(ctx, "SELECT state, mr_iid FROM merge_train_items WHERE id=?", depID).Scan(&depState, &depMRIID)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return domain.MergeTrainItem{}, err
		}
		if depState != string(domain.MergeTrainStateMerged) {
			it.BlockedByItemID = depID
			it.BlockedByMRIID = depMRIID
			break
		}
	}
	// Check if queue is frozen by an unknown merge_mr intent on any item in same queue.
	var frozenBy string
	err = tx.QueryRowContext(ctx, `SELECT i.item_id FROM merge_train_intents i
		JOIN merge_train_items m ON m.id=i.item_id
		WHERE m.repo_queue_key=? AND m.target_branch=? AND i.action='merge_mr' AND i.state IN ('in_progress','unknown')
		ORDER BY i.seq ASC LIMIT 1`,
		it.RepoQueueKey, it.TargetBranch,
	).Scan(&frozenBy)
	if err == nil {
		it.QueueFrozenByItemID = frozenBy
	} else if !errors.Is(err, sql.ErrNoRows) {
		return domain.MergeTrainItem{}, err
	}
	return it, nil
}

func computeMergeTrainDevDurationTx(ctx context.Context, tx *sql.Tx, itemID string, now time.Time) (int64, error) {
	rows, err := tx.QueryContext(ctx, `SELECT r.started_at, r.record
		FROM merge_train_revisions rev
		JOIN work_requests r ON r.id=rev.request_id
		WHERE rev.item_id=?`, itemID)
	if err != nil {
		return 0, err
	}
	defer func() { _ = rows.Close() }()
	var total int64
	for rows.Next() {
		var startedAt sql.NullString
		var raw []byte
		if err := rows.Scan(&startedAt, &raw); err != nil {
			return 0, err
		}
		if !startedAt.Valid || startedAt.String == "" {
			continue
		}
		st, err := time.Parse(time.RFC3339Nano, startedAt.String)
		if err != nil {
			continue
		}
		var req domain.Request
		if err := json.Unmarshal(raw, &req); err != nil {
			continue
		}
		end := now
		if req.Result != nil && req.Result.CreatedAt != "" {
			if at, err := time.Parse(time.RFC3339Nano, req.Result.CreatedAt); err == nil {
				end = at
			}
		}
		if end.After(st) {
			total += end.Sub(st).Milliseconds()
		}
	}
	return total, rows.Err()
}

func loadMergeTrainItemDetailTx(ctx context.Context, tx *sql.Tx, itemID string, externalEnabled bool) (domain.MergeTrainItemDetail, error) {
	now := time.Now().UTC()
	it, err := loadEnrichedMergeTrainItemTx(ctx, tx, itemID, externalEnabled, now)
	if err != nil {
		return domain.MergeTrainItemDetail{}, err
	}
	attempts, err := loadMergeTrainAttemptsTx(ctx, tx, itemID)
	if err != nil {
		return domain.MergeTrainItemDetail{}, err
	}
	intents, err := loadMergeTrainIntentsTx(ctx, tx, itemID)
	if err != nil {
		return domain.MergeTrainItemDetail{}, err
	}
	revs, err := loadMergeTrainRevisionsTx(ctx, tx, itemID)
	if err != nil {
		return domain.MergeTrainItemDetail{}, err
	}
	var planProg *domain.MergeTrainPlanProgress
	if it.DeliveryGroupID != "" {
		pp, err := computeMergeTrainPlanProgressTx(ctx, tx, it.DeliveryGroupID)
		if err != nil {
			return domain.MergeTrainItemDetail{}, err
		}
		planProg = &pp
	}
	var rec *domain.MergeTrainRecoveryGuide
	for i := len(intents) - 1; i >= 0; i-- {
		if intents[i].State == domain.RevisionDeliveryStateUnknown {
			rec = domain.BuildMergeTrainRecoveryGuide(it, intents[i])
			break
		}
	}
	return domain.MergeTrainItemDetail{
		Item:         it,
		Attempts:     attempts,
		Intents:      intents,
		Revisions:    revs,
		PlanProgress: planProg,
		Recovery:     rec,
	}, nil
}

func loadMergeTrainAttemptsTx(ctx context.Context, tx *sql.Tx, itemID string) ([]domain.MergeTrainAttempt, error) {
	rows, err := tx.QueryContext(ctx, `SELECT
		id, item_id, attempt_number, candidate_gen, request_id, approval_version,
		base_revision, source_request_revision, assembled_revision, outcome,
		checks_passed, checks_summary, review_passed, review_ref,
		epic_check_ran, epic_check_passed, epic_check_summary, epic_review_passed, epic_review_ref,
		ci_status, ci_summary, invalidated_reason, local_checks_ms, review_ms, ci_ms,
		started_at, coalesce(finished_at,'')
	FROM merge_train_attempts WHERE item_id=? ORDER BY attempt_number ASC`, itemID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []domain.MergeTrainAttempt{}
	for rows.Next() {
		var a domain.MergeTrainAttempt
		var outcome, ciStatus string
		var cp, rp, er, ecp, erp int
		if err := rows.Scan(
			&a.ID, &a.ItemID, &a.AttemptNumber, &a.CandidateGen, &a.RequestID, &a.ApprovalVersion,
			&a.BaseRevision, &a.SourceRequestRevision, &a.AssembledRevision, &outcome,
			&cp, &a.ChecksSummary, &rp, &a.ReviewRef,
			&er, &ecp, &a.EpicCheckSummary, &erp, &a.EpicReviewRef,
			&ciStatus, &a.CISummary, &a.InvalidatedReason, &a.LocalChecksMS, &a.ReviewMS, &a.CIMS,
			&a.StartedAt, &a.FinishedAt,
		); err != nil {
			return nil, err
		}
		a.Outcome = domain.MergeTrainAttemptOutcome(outcome)
		a.CIStatus = domain.MergeTrainCIStatus(ciStatus)
		a.ChecksPassed = cp == 1
		a.ReviewPassed = rp == 1
		a.EpicCheckRan = er == 1
		a.EpicCheckPassed = ecp == 1
		a.EpicReviewPassed = erp == 1
		out = append(out, a)
	}
	return out, rows.Err()
}

func loadMergeTrainIntentsTx(ctx context.Context, tx *sql.Tx, itemID string) ([]domain.MergeTrainIntent, error) {
	rows, err := tx.QueryContext(ctx, `SELECT
		seq, id, item_id, project_id, action, intent_key, candidate_gen, state,
		expected_base_revision, expected_head_revision,
		mr_id, mr_iid, mr_url, external_ref, merged_revision, outcome_summary,
		unknown_reason, failure_reason, resolution, resolution_reason,
		version, started_at, coalesce(finished_at,''), coalesce(resolved_at,'')
	FROM merge_train_intents WHERE item_id=? ORDER BY seq ASC`, itemID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []domain.MergeTrainIntent{}
	for rows.Next() {
		var in domain.MergeTrainIntent
		var action string
		if err := rows.Scan(
			&in.Seq, &in.ID, &in.ItemID, &in.ProjectID, &action, &in.IntentKey, &in.CandidateGen, &in.State,
			&in.ExpectedBaseRevision, &in.ExpectedHeadRevision,
			&in.MRID, &in.MRIID, &in.MRURL, &in.ExternalRef, &in.MergedRevision, &in.OutcomeSummary,
			&in.UnknownReason, &in.FailureReason, &in.Resolution, &in.ResolutionReason,
			&in.Version, &in.StartedAt, &in.FinishedAt, &in.ResolvedAt,
		); err != nil {
			return nil, err
		}
		in.Action = domain.MergeTrainIntentAction(action)
		out = append(out, in)
	}
	return out, rows.Err()
}

func loadMergeTrainRevisionsTx(ctx context.Context, tx *sql.Tx, itemID string) ([]domain.MergeTrainRevisionLink, error) {
	rows, err := tx.QueryContext(ctx,
		"SELECT item_id, request_id, revision_seq, attached_at FROM merge_train_revisions WHERE item_id=? ORDER BY revision_seq ASC",
		itemID,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []domain.MergeTrainRevisionLink{}
	for rows.Next() {
		var l domain.MergeTrainRevisionLink
		if err := rows.Scan(&l.ItemID, &l.RequestID, &l.RevisionSeq, &l.AttachedAt); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

type mergeTrainGroupUnitSnap struct {
	targetBranch string
	state        string
	epicReq      bool
	epicPass     bool
	revReq       bool
	epicRevPass  bool
	profile      string
}

func loadLatestGroupUnitsTx(ctx context.Context, tx *sql.Tx, groupID string) (map[string]mergeTrainGroupUnitSnap, []string, int, string, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT seq, coalesce(delivery_unit_id,''), target_branch, state,
		        epic_check_required, epic_check_passed, review_required, epic_review_passed, plan_final_check_profile
		 FROM merge_train_items WHERE delivery_group_id=? ORDER BY seq ASC`,
		groupID,
	)
	if err != nil {
		return nil, nil, 0, "", err
	}
	defer func() { _ = rows.Close() }()
	latestByUnit := make(map[string]mergeTrainGroupUnitSnap)
	var unitOrder []string
	var orphanCancelled int
	var fallbackTarget string
	for rows.Next() {
		var seq int64
		var unitID, targetBranch, st, prof string
		var epicReq, epicPass, revReq, epicRevPass int
		if err := rows.Scan(&seq, &unitID, &targetBranch, &st, &epicReq, &epicPass, &revReq, &epicRevPass, &prof); err != nil {
			return nil, nil, 0, "", err
		}
		if fallbackTarget == "" && targetBranch != "" {
			fallbackTarget = targetBranch
		}
		if unitID == "" {
			if st == string(domain.MergeTrainStateCancelled) {
				orphanCancelled++
				continue
			}
			unitID = fmt.Sprintf("seq:%d", seq)
		}
		if _, seen := latestByUnit[unitID]; !seen {
			unitOrder = append(unitOrder, unitID)
		}
		latestByUnit[unitID] = mergeTrainGroupUnitSnap{
			targetBranch: targetBranch,
			state:        st,
			epicReq:      epicReq == 1,
			epicPass:     epicPass == 1,
			revReq:       revReq == 1,
			epicRevPass:  epicRevPass == 1,
			profile:      prof,
		}
	}
	if err := rows.Err(); err != nil {
		return nil, nil, 0, "", err
	}
	return latestByUnit, unitOrder, orphanCancelled, fallbackTarget, nil
}

func computeMergeTrainPlanProgressTx(ctx context.Context, tx *sql.Tx, groupID string) (domain.MergeTrainPlanProgress, error) {
	latestByUnit, unitOrder, orphanCancelled, fallbackTarget, err := loadLatestGroupUnitsTx(ctx, tx, groupID)
	if err != nil {
		return domain.MergeTrainPlanProgress{}, err
	}
	p := domain.MergeTrainPlanProgress{GroupID: groupID, TargetBranch: fallbackTarget}
	if len(unitOrder) == 0 && orphanCancelled > 0 {
		p.TotalTasks = orphanCancelled
		p.RemainingTasks = orphanCancelled
		return p, nil
	}
	hasFinalCheck := false
	for _, uid := range unitOrder {
		u := latestByUnit[uid]
		if u.targetBranch != "" {
			p.TargetBranch = u.targetBranch
		}
		p.TotalTasks++
		if u.state == string(domain.MergeTrainStateMerged) {
			p.MergedTasks++
			if u.epicReq && (u.profile != "" || u.revReq) && (u.profile == "" || u.epicPass) && (!u.revReq || u.epicRevPass) {
				hasFinalCheck = true
			}
		}
	}
	p.RemainingTasks = p.TotalTasks - p.MergedTasks
	p.FinalCheckPassed = hasFinalCheck
	p.PlanAccepted = p.TotalTasks > 0 && p.MergedTasks == p.TotalTasks && p.FinalCheckPassed
	return p, nil
}

func resolveMergeTrainContinuationRangeTx(ctx context.Context, tx *sql.Tx, itemID, reqID string) (string, bool, []string, error) {
	contrib := []string{reqID}
	hasCont, err := hasTable(ctx, tx, "request_continuations")
	if err != nil || !hasCont {
		return "", false, contrib, err
	}
	// Walk parent_request_id upward through all continuation ancestors (including
	// unattached intermediate requests such as A -> B -> C where A and C are
	// attached to this item) and use the earliest attached ancestor's base.
	visited := map[string]bool{reqID: true}
	chain := []string{reqID}
	cur := reqID
	earliestAttachedIdx := 0
	for range 64 {
		var parentID string
		err := tx.QueryRowContext(ctx,
			"SELECT parent_request_id FROM request_continuations WHERE request_id=?",
			cur,
		).Scan(&parentID)
		if errors.Is(err, sql.ErrNoRows) || parentID == "" || visited[parentID] {
			break
		}
		if err != nil {
			return "", false, nil, err
		}
		visited[parentID] = true
		chain = append(chain, parentID)
		var attached int
		if err := tx.QueryRowContext(ctx,
			"SELECT count(*) FROM merge_train_revisions WHERE item_id=? AND request_id=?",
			itemID, parentID,
		).Scan(&attached); err != nil {
			return "", false, nil, err
		}
		if attached > 0 {
			earliestAttachedIdx = len(chain) - 1
		}
		cur = parentID
	}
	if earliestAttachedIdx == 0 {
		return "", false, contrib, nil
	}
	ancWS, hasAncWS, err := loadRequestWorkspace(ctx, tx, chain[earliestAttachedIdx])
	if err != nil || !hasAncWS || ancWS.BaseRevision == "" {
		return "", false, contrib, err
	}
	return ancWS.BaseRevision, true, chain[:earliestAttachedIdx+1], nil
}

func commitMergeTrainReceiptTx(ctx context.Context, tx *sql.Tx, m Mutation, status int, value any) (Result, error) {
	body, err := json.Marshal(value)
	if err != nil {
		return Result{}, err
	}
	res := Result{Status: status, Body: body}
	if err := resultReceipt(ctx, tx, m, res); err != nil {
		return Result{}, err
	}
	return res, tx.Commit()
}
