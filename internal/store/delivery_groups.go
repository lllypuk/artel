package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

const (
	projectDeliveryGroupingPolicyMethod = "PROJECT_DELIVERY_GROUPING_POLICY"
	deliveryGroupMethod                 = "DELIVERY_GROUP"
	deliveryUnitActionMethod            = "DELIVERY_UNIT_ACTION"
)

// SetProjectDeliveryGroupingPolicyInput updates owner-configured PR grouping
// mode rules for a project.
type SetProjectDeliveryGroupingPolicyInput struct {
	Actor           string                        `json:"-"`
	ExpectedVersion int64                         `json:"expected_version"`
	DefaultMode     domain.DeliveryGroupingMode   `json:"default_mode"`
	AllowedModes    []domain.DeliveryGroupingMode `json:"allowed_modes"`
}

// CreateDeliveryGroupInput creates an explicit PR delivery group for a single
// project bounded by an explicit goal or an explicit request list.
type CreateDeliveryGroupInput struct {
	Actor         string                            `json:"-"`
	ProjectID     string                            `json:"project_id"`
	SelectionKind domain.DeliveryGroupSelectionKind `json:"selection_kind"`
	GoalID        string                            `json:"goal_id,omitempty"`
	Goal          string                            `json:"goal,omitempty"`
	RequestedMode domain.DeliveryGroupingMode       `json:"requested_mode,omitempty"`
	TargetBranch  string                            `json:"target_branch,omitempty"`
	Members       []domain.DeliveryGroupMemberSpec  `json:"members,omitempty"`
}

// RecordDeliveryGroupDecisionInput records an explicit grouping decision (with
// mandatory explanation) for an auto-mode delivery group within project rules.
type RecordDeliveryGroupDecisionInput struct {
	Actor                         string                                 `json:"-"`
	ExpectedVersion               int64                                  `json:"expected_version"`
	ExpectedGroupingPolicyVersion *int64                                 `json:"expected_grouping_policy_version,omitempty"`
	PacketDigest                  string                                 `json:"packet_digest,omitempty"`
	DecidedBy                     domain.DeliveryDecisionSource          `json:"decided_by"`
	AgentLabel                    string                                 `json:"agent_label,omitempty"`
	Strategy                      domain.DeliveryGroupingStrategy        `json:"strategy"`
	Explanation                   string                                 `json:"explanation"`
	Units                         []domain.DeliveryUnitPartitionSpec     `json:"units,omitempty"`
	ValidateLiveDetail            func(domain.DeliveryGroupDetail) error `json:"-"`
}

// DeliveryGroupPage is a chronological page of delivery groups for a project.
type DeliveryGroupPage struct {
	InstanceID string                 `json:"instance_id"`
	Groups     []domain.DeliveryGroup `json:"groups"`
	NextAfter  int64                  `json:"next_after"`
	HasMore    bool                   `json:"has_more"`
}

// DeliveryUnitDeliveryDetail pairs one durable unit delivery record with its
// attempt history and optional reconciliation guide.
type DeliveryUnitDeliveryDetail struct {
	Delivery domain.DeliveryUnitDelivery           `json:"delivery"`
	Attempts []domain.DeliveryUnitDeliveryAttempt  `json:"attempts"`
	Recovery *domain.RevisionDeliveryRecoveryGuide `json:"recovery,omitempty"`
}

// DeliveryGroupRepoBinding holds the pinned local source repository identity
// shared by all member requests in a delivery group, along with loaded member
// workspace bindings for live Git identity verification. It is internal to
// store and app Git operations and is never exposed in public API responses.
type DeliveryGroupRepoBinding struct {
	ProjectRoot   string
	RepoCommonDir string
	Members       []DeliveryUnitMemberSource
}

var deliveryGroupsSchemaQueries = []string{
	"SELECT project_id,default_mode,allowed_modes_json,version,updated_at FROM project_delivery_group_policies LIMIT 0",
	"SELECT seq,id,project_id,selection_kind,goal_id,goal,requested_mode,target_branch,source_project_root,source_repo_common_dir,decision_state,resolved_strategy,decision_source,decision_agent_label,decision_explanation,decided_at,version,created_at,updated_at FROM delivery_groups LIMIT 0",
	"SELECT group_id,request_id,position,depends_on_json,review_required FROM delivery_group_members LIMIT 0",
	"SELECT id,group_id,project_id,unit_key,merge_order,depends_on_units_json,target_branch,delivery_branch,base_revision,assembled_revision,assembly_state,assembly_kind,had_conflict,conflict_summary,base_changed,version,created_at,updated_at FROM delivery_units LIMIT 0",
	"SELECT unit_id,group_id,request_id,position,source_base_revision,source_verified_revision,source_branch,source_review_required,source_review_id FROM delivery_unit_members LIMIT 0",
	"SELECT seq,id,unit_id,base_revision,head_revision,checks_passed,checks_summary,review_passed,review_ref,created_at FROM delivery_unit_verifications LIMIT 0",
	"SELECT seq,id,group_id,unit_id,project_id,idempotency_key,request_path,request_hash,action,target_branch,delivery_branch,base_revision,assembled_revision,state,version,attempt_count,active_attempt_id,project_policy_version,external_ref,outcome_summary,unknown_reason,failure_reason,resolution,resolution_reason,created_at,updated_at,finished_at,resolved_at FROM delivery_unit_deliveries LIMIT 0",
	"SELECT id,delivery_id,attempt_number,state,external_ref,failure_reason,unknown_reason,started_at,finished_at,resolution,resolved_at FROM delivery_unit_delivery_attempts LIMIT 0",
	"SELECT unit_id,group_id,delivery_branch,operation,previous_revision,target_revision,updated_at FROM delivery_unit_ref_intents LIMIT 0",
}

func migrateDeliveryGroups(ctx context.Context, tx *sql.Tx, version int) error {
	if version < 20 {
		if _, err := tx.ExecContext(ctx, deliveryGroupsSchema); err != nil {
			return fmt.Errorf("upgrade delivery groups schema: %w", err)
		}
	}
	if err := ensureDeliveryGroupColumnsTx(ctx, tx); err != nil {
		return err
	}
	if err := ensureDeliveryUnitRefIntentsTableTx(ctx, tx); err != nil {
		return err
	}
	if err := backfillDeliveryGroupMigrationsTx(ctx, tx); err != nil {
		return err
	}
	return requireSchemaQueries(ctx, tx, deliveryGroupsSchemaQueries, "invalid delivery groups schema")
}

func ensureDeliveryGroupColumnsTx(ctx context.Context, tx *sql.Tx) error {
	cols := []struct {
		table, column, ddl string
	}{
		{"delivery_groups", "goal_id", "ALTER TABLE delivery_groups ADD COLUMN goal_id TEXT NOT NULL DEFAULT ''"},
		{"delivery_groups", "source_project_root", "ALTER TABLE delivery_groups ADD COLUMN source_project_root TEXT NOT NULL DEFAULT ''"},
		{"delivery_groups", "source_repo_common_dir", "ALTER TABLE delivery_groups ADD COLUMN source_repo_common_dir TEXT NOT NULL DEFAULT ''"},
		{"delivery_group_members", "review_required", "ALTER TABLE delivery_group_members ADD COLUMN review_required INTEGER NOT NULL DEFAULT 0 CHECK(review_required IN (0,1))"},
	}
	for _, c := range cols {
		ok, err := hasColumn(ctx, tx, c.table, c.column)
		if err != nil {
			return err
		}
		if !ok {
			if _, err := tx.ExecContext(ctx, c.ddl); err != nil {
				return fmt.Errorf("upgrade %s.%s: %w", c.table, c.column, err)
			}
		}
	}
	return nil
}

func ensureDeliveryUnitRefIntentsTableTx(ctx context.Context, tx *sql.Tx) error {
	hasIntents, err := hasTable(ctx, tx, "delivery_unit_ref_intents")
	if err != nil || hasIntents {
		return err
	}
	_, err = tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS delivery_unit_ref_intents (
 unit_id TEXT PRIMARY KEY REFERENCES delivery_units(id),
 group_id TEXT NOT NULL REFERENCES delivery_groups(id),
 delivery_branch TEXT NOT NULL,
 operation TEXT NOT NULL CHECK(operation IN ('publish','delete')),
 previous_revision TEXT NOT NULL DEFAULT '',
 target_revision TEXT NOT NULL DEFAULT '',
 updated_at TEXT NOT NULL
)`)
	if err != nil {
		return fmt.Errorf("upgrade delivery_unit_ref_intents: %w", err)
	}
	return nil
}

func backfillDeliveryGroupMigrationsTx(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, `UPDATE delivery_group_members
 SET review_required=1
 WHERE review_required=0 AND (
  EXISTS (SELECT 1 FROM delivery_unit_members um WHERE um.group_id=delivery_group_members.group_id AND um.request_id=delivery_group_members.request_id AND um.source_review_required=1)
  OR EXISTS (SELECT 1 FROM work_requests r WHERE r.id=delivery_group_members.request_id AND r.review_required=1)
 )`); err != nil {
		return fmt.Errorf("backfill delivery_group_members.review_required: %w", err)
	}
	rows, err := tx.QueryContext(ctx, "SELECT id,project_id FROM delivery_groups WHERE source_project_root=''")
	if err != nil {
		return err
	}
	type pendingGroup struct{ id, projectID string }
	var groups []pendingGroup
	for rows.Next() {
		var g pendingGroup
		if err := rows.Scan(&g.id, &g.projectID); err != nil {
			_ = rows.Close()
			return err
		}
		groups = append(groups, g)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, g := range groups {
		specs, err := loadDeliveryGroupMemberSpecsTx(ctx, tx, g.id)
		if err != nil || len(specs) == 0 {
			continue
		}
		binding, err := resolveMembersRepoBindingTx(ctx, tx, g.projectID, specs, false)
		if err != nil || binding.ProjectRoot == "" {
			continue
		}
		if _, err := tx.ExecContext(ctx, `UPDATE delivery_groups
 SET source_project_root=?, source_repo_common_dir=?
 WHERE id=? AND source_project_root=''`, binding.ProjectRoot, binding.RepoCommonDir, g.id); err != nil {
			return fmt.Errorf("backfill delivery_groups repo binding: %w", err)
		}
	}
	return nil
}

// ProjectDeliveryGroupingPolicy returns the current PR grouping mode policy
// for projectID, defaulting to auto with all three modes allowed.
func (s *Store) ProjectDeliveryGroupingPolicy(ctx context.Context, projectID string) (domain.ProjectDeliveryGroupingPolicy, error) {
	if !observerUUID(projectID) {
		return domain.ProjectDeliveryGroupingPolicy{}, domain.Invalid("canonical project UUID required")
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return domain.ProjectDeliveryGroupingPolicy{}, err
	}
	defer func() { _ = tx.Rollback() }()
	if err := ensureProjectExistsTx(ctx, tx, projectID); err != nil {
		return domain.ProjectDeliveryGroupingPolicy{}, err
	}
	policy, err := loadProjectDeliveryGroupingPolicyTx(ctx, tx, projectID)
	if err != nil {
		return domain.ProjectDeliveryGroupingPolicy{}, err
	}
	return policy, tx.Commit()
}

// SetProjectDeliveryGroupingPolicy atomically updates a project's allowed PR
// grouping modes and default mode under the shared per-project delivery lock.
func (s *Store) SetProjectDeliveryGroupingPolicy(ctx context.Context, projectID, key string, in SetProjectDeliveryGroupingPolicyInput) (Result, error) {
	if err := domain.AuthorizeDeliveryGroupActor(in.Actor); err != nil {
		return Result{}, err
	}
	if !observerUUID(projectID) {
		return Result{}, domain.Invalid("canonical project UUID required")
	}
	if !observerUUID(key) {
		return Result{}, domain.Invalid("canonical idempotency UUID required")
	}
	if in.ExpectedVersion < 0 {
		return Result{}, domain.Invalid("non-negative expected_version required")
	}
	allowed, err := domain.NormalizeAllowedGroupingModes(in.AllowedModes)
	if err != nil {
		return Result{}, err
	}
	if !domain.ValidDeliveryGroupingMode(in.DefaultMode) || !slices.Contains(allowed, in.DefaultMode) {
		return Result{}, domain.Invalid("default_mode must be included in allowed_modes")
	}

	unlock, err := s.lockDeliveryPolicy(ctx, projectID)
	if err != nil {
		return Result{}, err
	}
	defer unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = tx.Rollback() }()

	normIn := SetProjectDeliveryGroupingPolicyInput{
		ExpectedVersion: in.ExpectedVersion,
		DefaultMode:     in.DefaultMode,
		AllowedModes:    allowed,
	}
	m := Mutation{
		Key:    key,
		Method: projectDeliveryGroupingPolicyMethod,
		Path:   "/v1/projects/" + projectID + "/delivery-grouping-policy",
		Hash:   observerHash(normIn),
	}
	if replay, found, err := resultReplay(ctx, tx, m, false); err != nil || found {
		if err != nil {
			return Result{}, err
		}
		return replay, tx.Commit()
	}
	if err := ensureWritableProjectTx(ctx, tx, projectID); err != nil {
		return Result{}, err
	}
	current, err := loadProjectDeliveryGroupingPolicyTx(ctx, tx, projectID)
	if err != nil {
		return Result{}, err
	}
	if err := checkPolicyVersion(in.ExpectedVersion, current.Version); err != nil {
		return Result{}, err
	}

	nextVersion := current.Version
	nextUpdated := current.UpdatedAt
	if current.Version == 0 || current.DefaultMode != in.DefaultMode || !slices.Equal(current.AllowedModes, allowed) {
		nextVersion = current.Version + 1
		nextUpdated = time.Now().UTC().Format(time.RFC3339Nano)
		if err := upsertProjectDeliveryGroupingPolicyTx(ctx, tx, projectID, in.DefaultMode, allowed, nextVersion, nextUpdated); err != nil {
			return Result{}, err
		}
	}
	out := domain.ProjectDeliveryGroupingPolicy{
		ProjectID:                      projectID,
		DefaultMode:                    in.DefaultMode,
		AllowedModes:                   allowed,
		Version:                        nextVersion,
		UpdatedAt:                      nextUpdated,
		RuntimeExternalDeliveryEnabled: false,
		RuntimeDeliveryScope:           domain.RuntimeDeliveryScopeLocal,
	}
	return commitDeliveryGroupReceiptTx(ctx, tx, m, 200, out)
}

func validateCreateDeliveryGroupInput(key string, in CreateDeliveryGroupInput) (string, error) {
	if err := domain.AuthorizeDeliveryGroupActor(in.Actor); err != nil {
		return "", err
	}
	if !observerUUID(in.ProjectID) {
		return "", domain.Invalid("canonical project UUID required")
	}
	if !observerUUID(key) {
		return "", domain.Invalid("canonical idempotency UUID required")
	}
	if err := validateCreateGroupSelectionAndGoal(in); err != nil {
		return "", err
	}
	if in.RequestedMode != "" && !domain.ValidDeliveryGroupingMode(in.RequestedMode) {
		return "", domain.Invalid("unsupported requested_mode")
	}
	targetBranch := strings.TrimSpace(in.TargetBranch)
	if targetBranch == "" {
		targetBranch = domain.DefaultDeliveryTargetBranch
	}
	if !domain.ValidDeliveryBranchName(targetBranch) {
		return "", domain.Invalid("invalid target_branch name")
	}
	if len(in.Members) > 0 || in.GoalID == "" {
		if err := validateCreateGroupMembers(in.Members); err != nil {
			return "", err
		}
	}
	return targetBranch, nil
}

func validateCreateGroupSelectionAndGoal(in CreateDeliveryGroupInput) error {
	if !domain.ValidDeliveryGroupSelectionKind(in.SelectionKind) {
		return domain.Invalid("selection_kind must be goal or request_list")
	}
	if in.GoalID != "" {
		if in.SelectionKind != domain.DeliveryGroupSelectionGoal {
			return domain.Invalid("goal_id is only allowed when selection_kind is goal")
		}
		if !domain.ValidDeliveryGoalID(in.GoalID) {
			return domain.Invalid("invalid delivery group goal_id")
		}
	}
	goalRequired := in.SelectionKind == domain.DeliveryGroupSelectionGoal && in.GoalID == ""
	if !validResultText(in.Goal, 2048, goalRequired) {
		if goalRequired {
			return domain.Invalid("non-empty goal or goal_id required when selection_kind is goal")
		}
		return domain.Invalid("invalid delivery group goal")
	}
	return nil
}

func validateCreateGroupMembers(members []domain.DeliveryGroupMemberSpec) error {
	for _, m := range members {
		if !observerUUID(m.RequestID) {
			return domain.Invalid("canonical member request UUID required")
		}
		for _, dep := range m.DependsOn {
			if !observerUUID(dep) {
				return domain.Invalid("canonical dependency request UUID required")
			}
		}
	}
	_, err := domain.ValidateMemberDependencies(members)
	return err
}

// CreateDeliveryGroup creates an explicit delivery group within one project.
// For fixed single_pr / separate_prs modes, initial PR units are materialized
// immediately in topological dependency order; for auto mode, the group starts
// in awaiting_decision until an explained grouping decision is recorded.
func (s *Store) CreateDeliveryGroup(ctx context.Context, key string, in CreateDeliveryGroupInput) (Result, error) {
	targetBranch, err := validateCreateDeliveryGroupInput(key, in)
	if err != nil {
		return Result{}, err
	}

	unlock, err := s.lockDeliveryPolicy(ctx, in.ProjectID)
	if err != nil {
		return Result{}, err
	}
	defer unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = tx.Rollback() }()

	normIn := in
	normIn.TargetBranch = targetBranch
	m := Mutation{
		Key:    key,
		Method: deliveryGroupMethod,
		Path:   "/acp/v1/projects/" + in.ProjectID + "/delivery-groups",
		Hash:   observerHash(normIn),
	}
	if replay, found, err := resultReplay(ctx, tx, m, false); err != nil || found {
		if err != nil {
			return Result{}, err
		}
		return replay, tx.Commit()
	}

	groupID, err := insertDeliveryGroupTx(ctx, tx, in, targetBranch)
	if err != nil {
		return Result{}, err
	}
	detail, err := loadDeliveryGroupDetailTx(ctx, tx, groupID)
	if err != nil {
		return Result{}, err
	}
	return commitDeliveryGroupReceiptTx(ctx, tx, m, 200, detail)
}

func insertDeliveryGroupTx(ctx context.Context, tx *sql.Tx, in CreateDeliveryGroupInput, targetBranch string) (string, error) {
	if err := ensureWritableProjectTx(ctx, tx, in.ProjectID); err != nil {
		return "", err
	}
	groupingPolicy, err := loadProjectDeliveryGroupingPolicyTx(ctx, tx, in.ProjectID)
	if err != nil {
		return "", err
	}
	requestedMode := in.RequestedMode
	if requestedMode == "" {
		requestedMode = groupingPolicy.DefaultMode
	}
	if !groupingPolicy.AllowsMode(requestedMode) {
		return "", domain.Conflict("requested grouping mode is disallowed by project policy")
	}
	members, err := resolveGroupMembersTx(ctx, tx, in)
	if err != nil {
		return "", err
	}
	if err := ensureGroupMembersBelongToProjectTx(ctx, tx, in.ProjectID, members); err != nil {
		return "", err
	}
	repoBinding, err := resolveMembersRepoBindingTx(ctx, tx, in.ProjectID, members, true)
	if err != nil {
		return "", err
	}

	groupID := uuid.NewV4().String()
	now := time.Now().UTC().Format(time.RFC3339Nano)
	decisionState := domain.DeliveryGroupDecisionAwaiting
	var resolvedStrategy domain.DeliveryGroupingStrategy
	var planned []domain.PlannedDeliveryUnit
	if requestedMode != domain.DeliveryGroupingModeAuto {
		decisionState = domain.DeliveryGroupDecisionFixed
		resolvedStrategy = domain.DeliveryGroupingStrategy(requestedMode)
		planned, err = domain.PlanDeliveryUnits(members, resolvedStrategy, nil)
		if err != nil {
			return "", err
		}
	}

	if _, err := tx.ExecContext(ctx, `INSERT INTO delivery_groups(
 id,project_id,selection_kind,goal_id,goal,requested_mode,target_branch,source_project_root,source_repo_common_dir,
 decision_state,resolved_strategy,version,created_at,updated_at
) VALUES(?,?,?,?,?,?,?,?,?,?,?,1,?,?)`,
		groupID, in.ProjectID, string(in.SelectionKind), in.GoalID, in.Goal, string(requestedMode),
		targetBranch, repoBinding.ProjectRoot, repoBinding.RepoCommonDir,
		decisionState, string(resolvedStrategy), now, now); err != nil {
		return "", err
	}
	if err := insertGroupMembersTx(ctx, tx, groupID, in.ProjectID, members); err != nil {
		return "", err
	}
	if len(planned) > 0 {
		if err := insertPlannedDeliveryUnitsTx(ctx, tx, groupID, in.ProjectID, targetBranch, planned, nil, now); err != nil {
			return "", err
		}
	}
	return groupID, nil
}

func resolveGroupMembersTx(ctx context.Context, tx *sql.Tx, in CreateDeliveryGroupInput) ([]domain.DeliveryGroupMemberSpec, error) {
	if in.GoalID == "" {
		return in.Members, nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT id FROM work_requests
 WHERE project_id=? AND json_extract(record,'$.delivery_goal_id')=?
 ORDER BY rowid ASC`, in.ProjectID, in.GoalID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	matched := []string{}
	matchedSet := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		matched = append(matched, id)
		matchedSet[id] = true
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(matched) == 0 {
		return nil, domain.Conflict("no requests explicitly bound to delivery goal_id in this project")
	}
	if len(in.Members) == 0 {
		out := make([]domain.DeliveryGroupMemberSpec, 0, len(matched))
		for _, id := range matched {
			out = append(out, domain.DeliveryGroupMemberSpec{RequestID: id})
		}
		return out, nil
	}
	if len(in.Members) != len(matched) {
		return nil, domain.Conflict("explicit members list does not match requests bound to delivery goal_id")
	}
	for _, m := range in.Members {
		if !matchedSet[m.RequestID] {
			return nil, domain.Conflict("explicit member request is not bound to delivery goal_id in this project")
		}
	}
	return in.Members, nil
}

func insertGroupMembersTx(ctx context.Context, tx *sql.Tx, groupID, projectID string, members []domain.DeliveryGroupMemberSpec) error {
	projReviewMode, err := projectReviewModeTx(ctx, tx, projectID)
	if err != nil {
		return err
	}
	for i, member := range members {
		depsJSON, err := json.Marshal(nonNilStrings(member.DependsOn))
		if err != nil {
			return err
		}
		reqRevReq := projReviewMode == domain.ReviewModeRevmux
		if !reqRevReq {
			var latched int
			if err := tx.QueryRowContext(ctx, "SELECT review_required FROM work_requests WHERE id=?", member.RequestID).Scan(&latched); err != nil {
				return err
			}
			reqRevReq = latched == 1
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO delivery_group_members(group_id,request_id,position,depends_on_json,review_required)
 VALUES(?,?,?,?,?)`, groupID, member.RequestID, i, string(depsJSON), boolToInt(reqRevReq)); err != nil {
			return err
		}
	}
	return nil
}

func validateRecordDecisionInput(groupID, key string, in RecordDeliveryGroupDecisionInput) error {
	if err := domain.AuthorizeDeliveryGroupActor(in.Actor); err != nil {
		return err
	}
	if !observerUUID(groupID) || !observerUUID(key) {
		return domain.Invalid("canonical group and idempotency UUIDs required")
	}
	if in.ExpectedVersion < 1 {
		return domain.Invalid("positive expected_version required")
	}
	if in.ExpectedGroupingPolicyVersion != nil && *in.ExpectedGroupingPolicyVersion < 0 {
		return domain.Invalid("non-negative expected_grouping_policy_version required")
	}
	if !domain.ValidDeliveryDecisionSource(in.DecidedBy) {
		return domain.Invalid("decided_by must be agent or owner")
	}
	if !validResultText(in.AgentLabel, 128, false) {
		return domain.Invalid("invalid agent_label")
	}
	if in.DecidedBy == domain.DeliveryDecisionSourceOwner && in.AgentLabel != "" {
		return domain.Invalid("agent_label is only allowed when decided_by is agent")
	}
	if in.PacketDigest != "" {
		if in.DecidedBy != domain.DeliveryDecisionSourceAgent {
			return domain.Invalid("packet_digest is only allowed when decided_by is agent")
		}
		if !validPacketDigestHex(in.PacketDigest) {
			return domain.Invalid("valid 64-hex packet_digest required")
		}
	}
	if !domain.ValidDeliveryGroupingStrategy(in.Strategy) {
		return domain.Invalid("unsupported grouping strategy")
	}
	if !validResultText(in.Explanation, 4096, true) {
		return domain.Invalid("non-empty grouping decision explanation required")
	}
	return nil
}

func validPacketDigestHex(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func deliveryGroupDecisionMutation(groupID, key string, in RecordDeliveryGroupDecisionInput) Mutation {
	path := "/acp/v1/delivery-groups/" + groupID + "/decision"
	if in.PacketDigest != "" {
		path += "/import"
	}
	return Mutation{
		Key:    key,
		Method: deliveryGroupMethod,
		Path:   path,
		Hash:   observerHash(in),
	}
}

// LookupDeliveryGroupDecisionReceipt performs a strictly read-only idempotency
// receipt lookup for a delivery group decision (or agent decision import)
// without writing to SQLite. It returns (receipt, nil) on exact replay,
// (nil, conflict) when key was already used for a different payload/digest/path,
// and (nil, nil) when no receipt exists for key.
func (s *Store) LookupDeliveryGroupDecisionReceipt(ctx context.Context, groupID, key string, in RecordDeliveryGroupDecisionInput) (*Result, error) {
	if err := validateRecordDecisionInput(groupID, key, in); err != nil {
		return nil, err
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	m := deliveryGroupDecisionMutation(groupID, key, in)
	replay, found, err := resultReplay(ctx, tx, m, false)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, tx.Commit()
	}
	return &replay, tx.Commit()
}

// RecordDeliveryGroupDecision records an explained grouping decision for an
// auto-mode delivery group within the project's live allowed grouping modes.
func (s *Store) RecordDeliveryGroupDecision(ctx context.Context, groupID, key string, in RecordDeliveryGroupDecisionInput) (Result, error) {
	if err := validateRecordDecisionInput(groupID, key, in); err != nil {
		return Result{}, err
	}

	projectID, err := s.deliveryGroupProjectID(ctx, groupID)
	if err != nil {
		return Result{}, err
	}
	unlock, err := s.lockDeliveryPolicy(ctx, projectID)
	if err != nil {
		return Result{}, err
	}
	defer unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = tx.Rollback() }()

	m := deliveryGroupDecisionMutation(groupID, key, in)
	if replay, found, err := resultReplay(ctx, tx, m, false); err != nil || found {
		if err != nil {
			return Result{}, err
		}
		return replay, tx.Commit()
	}
	if in.ValidateLiveDetail != nil {
		if _, err := resolveAndVerifyGroupRepoBindingTx(ctx, tx, groupID); err != nil {
			return Result{}, err
		}
		liveDetail, err := loadDeliveryGroupDetailTx(ctx, tx, groupID)
		if err != nil {
			return Result{}, err
		}
		if err := in.ValidateLiveDetail(liveDetail); err != nil {
			return Result{}, err
		}
	}

	if err := applyDeliveryGroupDecisionTx(ctx, tx, groupID, in); err != nil {
		return Result{}, err
	}
	detail, err := loadDeliveryGroupDetailTx(ctx, tx, groupID)
	if err != nil {
		return Result{}, err
	}
	return commitDeliveryGroupReceiptTx(ctx, tx, m, 200, detail)
}

func applyDeliveryGroupDecisionTx(ctx context.Context, tx *sql.Tx, groupID string, in RecordDeliveryGroupDecisionInput) error {
	group, err := loadDeliveryGroupTx(ctx, tx, groupID)
	if err != nil {
		return err
	}
	if err := ensureWritableProjectTx(ctx, tx, group.ProjectID); err != nil {
		return err
	}
	if err := domain.CheckVersion(in.ExpectedVersion, group.Version); err != nil {
		return err
	}
	if group.RequestedMode != domain.DeliveryGroupingModeAuto {
		return domain.Conflict("grouping decision is only allowed for auto-mode delivery groups")
	}
	if err := ensureGroupDecisionMutableTx(ctx, tx, groupID); err != nil {
		return err
	}
	binding, err := resolveAndVerifyGroupRepoBindingTx(ctx, tx, groupID)
	if err != nil {
		return err
	}
	if err := latchGroupRepoCommonDirTx(ctx, tx, groupID, binding.RepoCommonDir); err != nil {
		return err
	}

	members, err := loadDeliveryGroupMemberSpecsTx(ctx, tx, groupID)
	if err != nil {
		return err
	}
	planned, err := domain.PlanDeliveryUnits(members, in.Strategy, in.Units)
	if err != nil {
		return err
	}

	groupingPolicy, err := loadProjectDeliveryGroupingPolicyTx(ctx, tx, group.ProjectID)
	if err != nil {
		return err
	}
	if in.ExpectedGroupingPolicyVersion != nil && groupingPolicy.Version != *in.ExpectedGroupingPolicyVersion {
		return domain.Conflict("project grouping policy changed since decision packet was created")
	}
	hasCombined, hasMultiple := plannedUnitShapes(planned)
	if !groupingPolicy.AllowsAutoOutcome(hasCombined, hasMultiple) {
		return domain.Conflict("grouping decision exceeds project allowed grouping modes")
	}
	priorReviewRequired, err := loadLatchedGroupMemberReviewRequiredTx(ctx, tx, groupID)
	if err != nil {
		return err
	}
	if err := clearDeliveryGroupUnitsTx(ctx, tx, groupID); err != nil {
		return err
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if err := insertPlannedDeliveryUnitsTx(ctx, tx, groupID, group.ProjectID, group.TargetBranch, planned, priorReviewRequired, now); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE delivery_groups
 SET decision_state=?, resolved_strategy=?, decision_source=?, decision_agent_label=?, decision_explanation=?,
     decided_at=?, version=version+1, updated_at=?
 WHERE id=? AND version=?`,
		domain.DeliveryGroupDecisionDecided, string(in.Strategy), string(in.DecidedBy),
		in.AgentLabel, in.Explanation, now, now, groupID, group.Version)
	return err
}

// DeliveryGroupDetail returns the live operational and diagnostic view of one
// delivery group, including member readiness, per-unit verification and
// permission intersections, delivery outcomes, and real confirmed links.
func (s *Store) DeliveryGroupDetail(ctx context.Context, groupID string) (domain.DeliveryGroupDetail, error) {
	if !observerUUID(groupID) {
		return domain.DeliveryGroupDetail{}, domain.Invalid("canonical group UUID required")
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return domain.DeliveryGroupDetail{}, err
	}
	defer func() { _ = tx.Rollback() }()
	detail, err := loadDeliveryGroupDetailTx(ctx, tx, groupID)
	if err != nil {
		return domain.DeliveryGroupDetail{}, err
	}
	return detail, tx.Commit()
}

// ListDeliveryGroups returns a chronological page of delivery groups belonging
// to projectID.
func (s *Store) ListDeliveryGroups(ctx context.Context, projectID string, after int64, limit int) (DeliveryGroupPage, error) {
	if !observerUUID(projectID) {
		return DeliveryGroupPage{}, domain.Invalid("canonical project UUID required")
	}
	if limit == 0 {
		limit = 20
	}
	if after < 0 || limit < 1 || limit > 100 {
		return DeliveryGroupPage{}, domain.Invalid("invalid delivery group page")
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return DeliveryGroupPage{}, err
	}
	defer func() { _ = tx.Rollback() }()
	if err := ensureProjectExistsTx(ctx, tx, projectID); err != nil {
		return DeliveryGroupPage{}, err
	}
	var instanceID string
	if err := tx.QueryRowContext(ctx, "SELECT instance_id FROM metadata WHERE id=1").Scan(&instanceID); err != nil {
		return DeliveryGroupPage{}, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT seq,id,project_id,selection_kind,goal_id,goal,requested_mode,target_branch,
 decision_state,resolved_strategy,decision_source,decision_agent_label,decision_explanation,decided_at,
 version,created_at,updated_at
 FROM delivery_groups
 WHERE project_id=? AND seq>?
 ORDER BY seq ASC LIMIT ?`, projectID, after, limit+1)
	if err != nil {
		return DeliveryGroupPage{}, err
	}
	defer func() { _ = rows.Close() }()

	page := DeliveryGroupPage{
		InstanceID: instanceID,
		Groups:     []domain.DeliveryGroup{},
		NextAfter:  after,
	}
	for rows.Next() {
		g, err := scanDeliveryGroup(rows)
		if err != nil {
			return DeliveryGroupPage{}, err
		}
		if len(page.Groups) == limit {
			page.HasMore = true
			break
		}
		page.Groups = append(page.Groups, g)
		page.NextAfter = g.Seq
	}
	if err := rows.Err(); err != nil {
		return DeliveryGroupPage{}, err
	}
	return page, tx.Commit()
}

// DeliveryUnitDetail returns the live view of a single PR unit within groupID.
func (s *Store) DeliveryUnitDetail(ctx context.Context, groupID, unitID string) (domain.DeliveryUnitDetail, error) {
	if !observerUUID(groupID) || !observerUUID(unitID) {
		return domain.DeliveryUnitDetail{}, domain.Invalid("canonical group and unit UUIDs required")
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return domain.DeliveryUnitDetail{}, err
	}
	defer func() { _ = tx.Rollback() }()
	detail, err := loadDeliveryGroupDetailTx(ctx, tx, groupID)
	if err != nil {
		return domain.DeliveryUnitDetail{}, err
	}
	for _, u := range detail.Units {
		if u.Unit.ID == unitID {
			return u, tx.Commit()
		}
	}
	return domain.DeliveryUnitDetail{}, &domain.Error{Code: "not_found", Message: "delivery unit not found"}
}

// DeliveryUnitDeliveryDetail returns one unit delivery record alongside its
// attempt log and optional reconciliation guide.
func (s *Store) DeliveryUnitDeliveryDetail(ctx context.Context, groupID, unitID, deliveryID string) (DeliveryUnitDeliveryDetail, error) {
	if !observerUUID(groupID) || !observerUUID(unitID) || !observerUUID(deliveryID) {
		return DeliveryUnitDeliveryDetail{}, domain.Invalid("canonical group, unit, and delivery UUIDs required")
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return DeliveryUnitDeliveryDetail{}, err
	}
	defer func() { _ = tx.Rollback() }()
	d, err := loadDeliveryUnitDeliveryTx(ctx, tx, groupID, unitID, deliveryID)
	if err != nil {
		return DeliveryUnitDeliveryDetail{}, err
	}
	attempts, err := loadDeliveryUnitDeliveryAttemptsTx(ctx, tx, deliveryID)
	if err != nil {
		return DeliveryUnitDeliveryDetail{}, err
	}
	return DeliveryUnitDeliveryDetail{
		Delivery: d,
		Attempts: attempts,
		Recovery: domain.BuildDeliveryUnitRecoveryGuide(d),
	}, tx.Commit()
}

func (s *Store) deliveryGroupProjectID(ctx context.Context, groupID string) (string, error) {
	var projectID string
	err := s.db.QueryRowContext(ctx, "SELECT project_id FROM delivery_groups WHERE id=?", groupID).Scan(&projectID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", &domain.Error{Code: "not_found", Message: "delivery group not found"}
	}
	return projectID, err
}

func commitDeliveryGroupReceiptTx(ctx context.Context, tx *sql.Tx, m Mutation, status int, out any) (Result, error) {
	body, err := json.Marshal(out)
	if err != nil {
		return Result{}, err
	}
	res := Result{Status: status, Body: body}
	if err := resultReceipt(ctx, tx, m, res); err != nil {
		return Result{}, err
	}
	return res, tx.Commit()
}

func loadProjectDeliveryGroupingPolicyTx(ctx context.Context, tx *sql.Tx, projectID string) (domain.ProjectDeliveryGroupingPolicy, error) {
	out := domain.DefaultProjectDeliveryGroupingPolicy(projectID)
	has, err := hasTable(ctx, tx, "project_delivery_group_policies")
	if err != nil || !has {
		return out, err
	}
	var defaultMode, allowedJSON string
	err = tx.QueryRowContext(ctx, `SELECT default_mode,allowed_modes_json,version,updated_at
 FROM project_delivery_group_policies WHERE project_id=?`, projectID).Scan(&defaultMode, &allowedJSON, &out.Version, &out.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return out, nil
	}
	if err != nil {
		return domain.ProjectDeliveryGroupingPolicy{}, err
	}
	var allowed []domain.DeliveryGroupingMode
	if err := json.Unmarshal([]byte(allowedJSON), &allowed); err != nil {
		return domain.ProjectDeliveryGroupingPolicy{}, err
	}
	out.DefaultMode = domain.DeliveryGroupingMode(defaultMode)
	out.AllowedModes = allowed
	return out, nil
}

func upsertProjectDeliveryGroupingPolicyTx(
	ctx context.Context,
	tx *sql.Tx,
	projectID string,
	defaultMode domain.DeliveryGroupingMode,
	allowed []domain.DeliveryGroupingMode,
	version int64,
	updatedAt string,
) error {
	raw, err := json.Marshal(allowed)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO project_delivery_group_policies(
 project_id,default_mode,allowed_modes_json,version,updated_at
) VALUES(?,?,?,?,?)
ON CONFLICT(project_id) DO UPDATE SET
 default_mode=excluded.default_mode,
 allowed_modes_json=excluded.allowed_modes_json,
 version=excluded.version,
 updated_at=excluded.updated_at`, projectID, string(defaultMode), string(raw), version, updatedAt)
	return err
}

func ensureGroupMembersBelongToProjectTx(ctx context.Context, tx *sql.Tx, projectID string, members []domain.DeliveryGroupMemberSpec) error {
	for _, m := range members {
		var reqProjectID string
		err := tx.QueryRowContext(ctx, "SELECT project_id FROM work_requests WHERE id=?", m.RequestID).Scan(&reqProjectID)
		if errors.Is(err, sql.ErrNoRows) {
			return &domain.Error{Code: "not_found", Message: "member request not found"}
		}
		if err != nil {
			return err
		}
		if reqProjectID != projectID {
			return domain.Conflict("all delivery group requests must belong to the same project")
		}
	}
	return nil
}

func insertPlannedDeliveryUnitsTx(
	ctx context.Context,
	tx *sql.Tx,
	groupID, projectID, targetBranch string,
	planned []domain.PlannedDeliveryUnit,
	priorReviewRequired map[string]bool,
	now string,
) error {
	projReviewMode, err := projectReviewModeTx(ctx, tx, projectID)
	if err != nil {
		return err
	}
	keyToID := make(map[string]string, len(planned))
	for _, p := range planned {
		keyToID[p.UnitKey] = uuid.NewV4().String()
	}
	for _, p := range planned {
		unitID := keyToID[p.UnitKey]
		depIDs := make([]string, 0, len(p.DependsOnUnits))
		for _, depKey := range p.DependsOnUnits {
			depIDs = append(depIDs, keyToID[depKey])
		}
		depsJSON, err := json.Marshal(depIDs)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO delivery_units(
 id,group_id,project_id,unit_key,merge_order,depends_on_units_json,target_branch,
 assembly_state,version,created_at,updated_at
) VALUES(?,?,?,?,?,?,?,'pending',1,?,?)`,
			unitID, groupID, projectID, p.UnitKey, p.MergeOrder, string(depsJSON), targetBranch, now, now); err != nil {
			return err
		}
		for pos, reqID := range p.RequestIDs {
			reqRevReq := priorReviewRequired[reqID] || projReviewMode == domain.ReviewModeRevmux
			if !reqRevReq {
				var latched int
				if err := tx.QueryRowContext(ctx, "SELECT review_required FROM work_requests WHERE id=?", reqID).Scan(&latched); err != nil {
					return err
				}
				reqRevReq = latched == 1
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO delivery_unit_members(
 unit_id,group_id,request_id,position,source_review_required
) VALUES(?,?,?,?,?)`, unitID, groupID, reqID, pos, boolToInt(reqRevReq)); err != nil {
				return err
			}
			if reqRevReq {
				if _, err := tx.ExecContext(ctx, "UPDATE delivery_group_members SET review_required=1 WHERE group_id=? AND request_id=?", groupID, reqID); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func loadLatchedGroupMemberReviewRequiredTx(ctx context.Context, tx *sql.Tx, groupID string) (map[string]bool, error) {
	latched := map[string]bool{}
	for _, query := range []string{
		"SELECT request_id FROM delivery_group_members WHERE group_id=? AND review_required=1",
		"SELECT request_id FROM delivery_unit_members WHERE group_id=? AND source_review_required=1",
	} {
		rows, err := tx.QueryContext(ctx, query, groupID)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var reqID string
			if err := rows.Scan(&reqID); err != nil {
				_ = rows.Close()
				return nil, err
			}
			latched[reqID] = true
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		if err := rows.Close(); err != nil {
			return nil, err
		}
	}
	return latched, nil
}

func resolveMembersRepoBindingTx(ctx context.Context, tx *sql.Tx, projectID string, members []domain.DeliveryGroupMemberSpec, requireActiveWorkspaces bool) (DeliveryGroupRepoBinding, error) {
	if len(members) == 0 {
		return DeliveryGroupRepoBinding{}, domain.Invalid("delivery group requires at least one explicit request")
	}
	var fallbackProjectRoot string
	if err := tx.QueryRowContext(ctx, "SELECT root_path FROM projects WHERE id=?", projectID).Scan(&fallbackProjectRoot); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return DeliveryGroupRepoBinding{}, &domain.Error{Code: "not_found", Message: "project not found"}
		}
		return DeliveryGroupRepoBinding{}, err
	}

	var commonRoot, commonDir string
	for _, m := range members {
		root, dir, err := resolveSingleMemberRepoBindingTx(ctx, tx, m.RequestID, fallbackProjectRoot, requireActiveWorkspaces)
		if err != nil {
			return DeliveryGroupRepoBinding{}, err
		}
		if commonRoot == "" {
			commonRoot = root
		} else if commonRoot != root {
			return DeliveryGroupRepoBinding{}, domain.Conflict("delivery group members belong to different source repositories")
		}
		if dir != "" {
			if commonDir == "" {
				commonDir = dir
			} else if commonDir != dir {
				return DeliveryGroupRepoBinding{}, domain.Conflict("delivery group members have incompatible source repository identities")
			}
		}
	}
	return DeliveryGroupRepoBinding{
		ProjectRoot:   commonRoot,
		RepoCommonDir: commonDir,
	}, nil
}

func resolveSingleMemberRepoBindingTx(ctx context.Context, tx *sql.Tx, requestID, fallbackProjectRoot string, requireActiveWorkspaces bool) (projectRoot, repoCommonDir string, err error) {
	ws, hasWS, err := loadRequestWorkspace(ctx, tx, requestID)
	if err != nil {
		return "", "", err
	}
	var queuedWorkspace string
	if hasQueue, qErr := hasTable(ctx, tx, "acp_request_queue"); qErr != nil {
		return "", "", qErr
	} else if hasQueue {
		scanErr := tx.QueryRowContext(ctx, "SELECT workspace FROM acp_request_queue WHERE request_id=?", requestID).Scan(&queuedWorkspace)
		if scanErr != nil && !errors.Is(scanErr, sql.ErrNoRows) {
			return "", "", scanErr
		}
	}
	if hasWS {
		if requireActiveWorkspaces && (ws.State == RequestWorkspaceCleaning || ws.State == RequestWorkspaceCleaned) {
			return "", "", domain.Conflict("delivery group member workspace is cleaning or already cleaned")
		}
		if ws.ProjectRoot == "" || ws.RepoCommonDir == "" {
			return "", "", domain.Conflict("delivery group member has incomplete source repository binding")
		}
		if queuedWorkspace != "" && queuedWorkspace != ws.ProjectRoot {
			return "", "", domain.Conflict("delivery group member workspace does not match its queued repository binding")
		}
		return ws.ProjectRoot, ws.RepoCommonDir, nil
	}
	if queuedWorkspace != "" {
		return queuedWorkspace, "", nil
	}
	return fallbackProjectRoot, "", nil
}

func resolveAndVerifyGroupRepoBindingTx(ctx context.Context, tx *sql.Tx, groupID string) (DeliveryGroupRepoBinding, error) {
	var projectID, storedRoot, storedDir string
	err := tx.QueryRowContext(ctx, `SELECT project_id,source_project_root,source_repo_common_dir
 FROM delivery_groups WHERE id=?`, groupID).Scan(&projectID, &storedRoot, &storedDir)
	if errors.Is(err, sql.ErrNoRows) {
		return DeliveryGroupRepoBinding{}, &domain.Error{Code: "not_found", Message: "delivery group not found"}
	}
	if err != nil {
		return DeliveryGroupRepoBinding{}, err
	}
	specs, err := loadDeliveryGroupMemberSpecsTx(ctx, tx, groupID)
	if err != nil {
		return DeliveryGroupRepoBinding{}, err
	}
	memberBinding, err := resolveMembersRepoBindingTx(ctx, tx, projectID, specs, false)
	if err != nil {
		return DeliveryGroupRepoBinding{}, err
	}
	if storedRoot != "" && memberBinding.ProjectRoot != storedRoot {
		return DeliveryGroupRepoBinding{}, domain.Conflict("delivery group member repository does not match group source repository")
	}
	if storedDir != "" && memberBinding.RepoCommonDir != "" && memberBinding.RepoCommonDir != storedDir {
		return DeliveryGroupRepoBinding{}, domain.Conflict("delivery group member repository identity does not match group source repository")
	}
	out := DeliveryGroupRepoBinding{
		ProjectRoot:   storedRoot,
		RepoCommonDir: storedDir,
	}
	if out.ProjectRoot == "" {
		out.ProjectRoot = memberBinding.ProjectRoot
	}
	if out.RepoCommonDir == "" {
		out.RepoCommonDir = memberBinding.RepoCommonDir
	}
	return out, nil
}

func latchGroupRepoCommonDirTx(ctx context.Context, tx *sql.Tx, groupID, repoCommonDir string) error {
	if repoCommonDir == "" {
		return nil
	}
	_, err := tx.ExecContext(ctx, `UPDATE delivery_groups
 SET source_repo_common_dir=?
 WHERE id=? AND source_repo_common_dir=''`, repoCommonDir, groupID)
	return err
}

func ensureGroupDecisionMutableTx(ctx context.Context, tx *sql.Tx, groupID string) error {
	var existingDeliveries int
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM delivery_unit_deliveries WHERE group_id=?", groupID).Scan(&existingDeliveries); err != nil {
		return err
	}
	if existingDeliveries > 0 {
		return domain.Conflict("cannot replace grouping decision after delivery attempts have started")
	}
	var startedUnits int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM delivery_units
 WHERE group_id=? AND (assembly_state != 'pending' OR delivery_branch != '' OR base_revision != '' OR assembled_revision != '' OR had_conflict = 1)`, groupID).Scan(&startedUnits); err != nil {
		return err
	}
	if startedUnits > 0 {
		return domain.Conflict("cannot replace grouping decision after unit assembly has started")
	}
	if err := ensureNoPendingGroupRefIntentsTx(ctx, tx, groupID); err != nil {
		return err
	}
	var existingVerifications int
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM delivery_unit_verifications WHERE unit_id IN (SELECT id FROM delivery_units WHERE group_id=?)", groupID).Scan(&existingVerifications); err != nil {
		return err
	}
	if existingVerifications > 0 {
		return domain.Conflict("cannot replace grouping decision after unit verification has been recorded")
	}
	return nil
}

func ensureNoPendingGroupRefIntentsTx(ctx context.Context, tx *sql.Tx, groupID string) error {
	has, err := hasTable(ctx, tx, "delivery_unit_ref_intents")
	if err != nil || !has {
		return err
	}
	var pendingIntents int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM delivery_unit_ref_intents
 WHERE group_id=? OR unit_id IN (SELECT id FROM delivery_units WHERE group_id=?)`, groupID, groupID).Scan(&pendingIntents); err != nil {
		return err
	}
	if pendingIntents > 0 {
		return domain.Conflict("cannot replace grouping decision while a delivery unit ref transition intent is pending; recover preparation first")
	}
	return nil
}

func clearDeliveryGroupUnitsTx(ctx context.Context, tx *sql.Tx, groupID string) error {
	if err := ensureNoPendingGroupRefIntentsTx(ctx, tx, groupID); err != nil {
		return err
	}
	if hasMT, err := hasTable(ctx, tx, "merge_train_items"); err != nil {
		return err
	} else if hasMT {
		var activeMT int
		if err := tx.QueryRowContext(ctx,
			"SELECT count(*) FROM merge_train_items WHERE delivery_group_id=? AND state!='cancelled'",
			groupID,
		).Scan(&activeMT); err != nil {
			return err
		}
		if activeMT > 0 {
			return domain.Conflict("cannot replace grouping decision while non-cancelled merge train items reference this delivery group")
		}
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM delivery_unit_verifications WHERE unit_id IN (SELECT id FROM delivery_units WHERE group_id=?)", groupID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM delivery_unit_members WHERE group_id=?", groupID); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, "DELETE FROM delivery_units WHERE group_id=?", groupID)
	return err
}

func plannedUnitShapes(planned []domain.PlannedDeliveryUnit) (hasCombined, hasMultiple bool) {
	hasMultiple = len(planned) > 1
	for _, p := range planned {
		if len(p.RequestIDs) > 1 {
			hasCombined = true
		}
	}
	return hasCombined, hasMultiple
}

func nonNilStrings(in []string) []string {
	if len(in) == 0 {
		return []string{}
	}
	return append([]string{}, in...)
}

type liveMemberEval struct {
	Status       domain.DeliveryGroupMemberStatus
	Policy       domain.RequestDeliveryPolicy
	Workspace    RequestWorkspace
	HasWorkspace bool
	Request      domain.Request
	ReviewID     string
}

func evaluateLiveGroupMemberTx(ctx context.Context, tx *sql.Tx, projectID string, projectReviewMode domain.ReviewMode, spec domain.DeliveryGroupMemberSpec) (liveMemberEval, error) {
	req, err := requestRecord[domain.Request](tx.QueryRowContext(ctx, "SELECT record FROM work_requests WHERE id=?", spec.RequestID))
	if err != nil {
		return liveMemberEval{}, err
	}
	pol, err := loadRequestDeliveryPolicyTx(ctx, tx, req.ID, projectID)
	if err != nil {
		return liveMemberEval{}, err
	}
	ws, hasWS, err := loadRequestWorkspace(ctx, tx, req.ID)
	if err != nil {
		return liveMemberEval{}, err
	}
	reviewRequired := req.ReviewRequired || projectReviewMode == domain.ReviewModeRevmux

	status := domain.DeliveryGroupMemberStatus{
		RequestID:            req.ID,
		RequestState:         req.State,
		DependsOn:            nonNilStrings(spec.DependsOn),
		ReviewRequired:       reviewRequired,
		EffectivePermissions: pol.Effective,
	}
	if hasWS {
		status.BaseRevision = ws.BaseRevision
		status.Branch = ws.Branch
	}
	if req.Result != nil {
		status.VerifiedRevision = req.Result.Revision
	}

	var reviewID string
	switch req.State {
	case "done":
		readiness, blockedReason, revOK, revID, err := evaluateDoneMemberTx(ctx, tx, req, ws, hasWS)
		if err != nil {
			return liveMemberEval{}, err
		}
		status.Readiness = readiness
		status.BlockedReason = blockedReason
		status.ReviewSatisfied = revOK
		reviewID = revID
	case domain.RequestClosedExternal:
		status.Readiness = domain.DeliveryMemberReadinessBlocked
		status.BlockedReason = "request_closed_external"
	case domain.RequestPlanRejected:
		status.Readiness = domain.DeliveryMemberReadinessBlocked
		status.BlockedReason = "request_rejected"
	default:
		readiness, blockedReason, err := evaluateOpenMemberTx(ctx, tx, req.ID)
		if err != nil {
			return liveMemberEval{}, err
		}
		status.Readiness = readiness
		status.BlockedReason = blockedReason
	}

	return liveMemberEval{
		Status:       status,
		Policy:       pol,
		Workspace:    ws,
		HasWorkspace: hasWS,
		Request:      req,
		ReviewID:     reviewID,
	}, nil
}

func evaluateDoneMemberTx(
	ctx context.Context,
	tx *sql.Tx,
	req domain.Request,
	ws RequestWorkspace,
	hasWS bool,
) (readiness, blockedReason string, reviewSatisfied bool, reviewID string, err error) {
	if req.Result == nil || !validRevision(req.Result.Revision) {
		return domain.DeliveryMemberReadinessBlocked, "missing_verified_result", false, "", nil
	}
	if !hasWS || ws.State != RequestWorkspaceReady || !validRevision(ws.BaseRevision) {
		return domain.DeliveryMemberReadinessBlocked, "workspace_not_ready", false, "", nil
	}
	revID, revErr := loadPassingClosedRequestReviewTx(ctx, tx, req.ID, ws.BaseRevision, req.Result.Revision, req.Result.Cards)
	if revErr == nil && revID != "" {
		return domain.DeliveryMemberReadinessReady, "", true, revID, nil
	}
	var dErr *domain.Error
	if revErr != nil && !errors.As(revErr, &dErr) {
		return "", "", false, "", revErr
	}
	if req.ReviewRequired {
		return domain.DeliveryMemberReadinessBlocked, "missing_verified_review", false, "", nil
	}
	// Request was closed in coordinator mode without a revmux review record;
	// reviewSatisfied remains strictly false so any latched or active revmux
	// requirement on the unit cannot bypass mandatory review without real evidence.
	return domain.DeliveryMemberReadinessReady, "", false, "", nil
}

func evaluateOpenMemberTx(ctx context.Context, tx *sql.Tx, requestID string) (string, string, error) {
	var hasBlockedAssignment bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM acp_assignments WHERE request_id=? AND phase='blocked')", requestID).Scan(&hasBlockedAssignment); err != nil {
		return "", "", err
	}
	if hasBlockedAssignment {
		return domain.DeliveryMemberReadinessBlocked, "acp_assignment_blocked", nil
	}
	var hasOpenDecision bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM request_decisions WHERE request_id=? AND coalesce(json_extract(record,'$.choice'),'')='')", requestID).Scan(&hasOpenDecision); err != nil {
		return "", "", err
	}
	if hasOpenDecision {
		return domain.DeliveryMemberReadinessBlocked, "awaiting_owner_decision", nil
	}
	return domain.DeliveryMemberReadinessPending, "", nil
}

func loadPassingClosedRequestReviewTx(ctx context.Context, tx *sql.Tx, requestID, baseRev, headRev string, cards []domain.VerifiedCard) (string, error) {
	var raw []byte
	err := tx.QueryRowContext(ctx, "SELECT record FROM request_reviews WHERE request_id=? ORDER BY round DESC LIMIT 1", requestID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return "", domain.Conflict("mandatory revmux review required")
	}
	if err != nil {
		return "", err
	}
	var latest domain.RequestReview
	if err := json.Unmarshal(raw, &latest); err != nil {
		return "", err
	}
	if err := reviewMatchesClosedRequestTx(ctx, tx, latest, requestID, baseRev, headRev, cards); err != nil {
		return "", err
	}
	return latest.ID, nil
}

func loadDeliveryGroupDetailTx(ctx context.Context, tx *sql.Tx, groupID string) (domain.DeliveryGroupDetail, error) {
	group, err := loadDeliveryGroupTx(ctx, tx, groupID)
	if err != nil {
		return domain.DeliveryGroupDetail{}, err
	}
	groupingPolicy, err := loadProjectDeliveryGroupingPolicyTx(ctx, tx, group.ProjectID)
	if err != nil {
		return domain.DeliveryGroupDetail{}, err
	}
	projPolicy, err := loadProjectDeliveryPolicyTx(ctx, tx, group.ProjectID)
	if err != nil {
		return domain.DeliveryGroupDetail{}, err
	}
	projReviewMode, err := projectReviewModeTx(ctx, tx, group.ProjectID)
	if err != nil {
		return domain.DeliveryGroupDetail{}, err
	}
	memberSpecs, err := loadDeliveryGroupMemberSpecsTx(ctx, tx, groupID)
	if err != nil {
		return domain.DeliveryGroupDetail{}, err
	}

	evalByReq := make(map[string]liveMemberEval, len(memberSpecs))
	memberStatuses := make([]domain.DeliveryGroupMemberStatus, 0, len(memberSpecs))
	memberPolicies := make([]domain.RequestDeliveryPolicy, 0, len(memberSpecs))
	for _, spec := range memberSpecs {
		ev, err := evaluateLiveGroupMemberTx(ctx, tx, group.ProjectID, projReviewMode, spec)
		if err != nil {
			return domain.DeliveryGroupDetail{}, err
		}
		evalByReq[spec.RequestID] = ev
		memberStatuses = append(memberStatuses, ev.Status)
		memberPolicies = append(memberPolicies, ev.Policy)
	}

	units, err := loadDeliveryUnitsDetailTx(ctx, tx, group, projPolicy, projReviewMode, evalByReq)
	if err != nil {
		return domain.DeliveryGroupDetail{}, err
	}

	modeAllowed := isGroupModeAllowedNow(group, groupingPolicy, units)
	groupPerms := domain.IntersectDeliveryPolicies(projPolicy, memberPolicies)
	status, blocking := domain.ComputeDeliveryGroupStatus(group, modeAllowed, units)

	return domain.DeliveryGroupDetail{
		Group:           group,
		Status:          status,
		GroupingPolicy:  groupingPolicy,
		ModeAllowedNow:  modeAllowed,
		Permissions:     groupPerms,
		Members:         memberStatuses,
		Units:           units,
		BlockingReasons: blocking,
	}, nil
}

func isGroupModeAllowedNow(group domain.DeliveryGroup, policy domain.ProjectDeliveryGroupingPolicy, units []domain.DeliveryUnitDetail) bool {
	if !policy.AllowsMode(group.RequestedMode) {
		return false
	}
	if group.RequestedMode != domain.DeliveryGroupingModeAuto || group.DecisionState != domain.DeliveryGroupDecisionDecided {
		return true
	}
	hasCombined := false
	for _, u := range units {
		if len(u.Members) > 1 {
			hasCombined = true
		}
	}
	return policy.AllowsAutoOutcome(hasCombined, len(units) > 1)
}

func loadDeliveryUnitsDetailTx(
	ctx context.Context,
	tx *sql.Tx,
	group domain.DeliveryGroup,
	projPolicy domain.ProjectDeliveryPolicy,
	projReviewMode domain.ReviewMode,
	evalByReq map[string]liveMemberEval,
) ([]domain.DeliveryUnitDetail, error) {
	rawUnits, err := loadDeliveryUnitsTx(ctx, tx, group.ID)
	if err != nil {
		return nil, err
	}
	out := make([]domain.DeliveryUnitDetail, 0, len(rawUnits))
	readinessByUnit := make(map[string]string, len(rawUnits))
	for _, u := range rawUnits {
		detail, err := buildDeliveryUnitDetailTx(ctx, tx, u, projPolicy, projReviewMode, evalByReq, readinessByUnit)
		if err != nil {
			return nil, err
		}
		readinessByUnit[u.ID] = detail.ReadinessState
		out = append(out, detail)
	}
	return out, nil
}

func buildDeliveryUnitDetailTx(
	ctx context.Context,
	tx *sql.Tx,
	u domain.DeliveryUnit,
	projPolicy domain.ProjectDeliveryPolicy,
	projReviewMode domain.ReviewMode,
	evalByReq map[string]liveMemberEval,
	readinessByUnit map[string]string,
) (domain.DeliveryUnitDetail, error) {
	unitMembers, err := loadDeliveryUnitMembersTx(ctx, tx, u.ID, evalByReq)
	if err != nil {
		return domain.DeliveryUnitDetail{}, err
	}
	verifications, err := loadDeliveryUnitVerificationsTx(ctx, tx, u.ID)
	if err != nil {
		return domain.DeliveryUnitDetail{}, err
	}
	deliveries, err := loadDeliveryUnitDeliveriesTx(ctx, tx, u.ID, u.UnitKey)
	if err != nil {
		return domain.DeliveryUnitDetail{}, err
	}

	unitPolicies := make([]domain.RequestDeliveryPolicy, 0, len(unitMembers))
	reviewRequired := projReviewMode == domain.ReviewModeRevmux
	for _, m := range unitMembers {
		ev := evalByReq[m.RequestID]
		unitPolicies = append(unitPolicies, ev.Policy)
		if ev.Status.ReviewRequired || m.SourceReviewRequired {
			reviewRequired = true
		}
	}

	directSingleVerified := false
	if len(unitMembers) == 1 && u.AssemblyState == domain.DeliveryUnitAssemblyAssembled &&
		u.AssemblyKind == domain.DeliveryUnitAssemblyKindDirectRequest && !u.HadConflict {
		ev := evalByReq[unitMembers[0].RequestID]
		directSingleVerified = ev.Status.Readiness == domain.DeliveryMemberReadinessReady &&
			ev.Status.BaseRevision == u.BaseRevision &&
			ev.Status.VerifiedRevision == u.AssembledRevision &&
			(!reviewRequired || (ev.Status.ReviewSatisfied && ev.ReviewID != ""))
	}

	verEval := domain.EvaluateDeliveryUnitVerification(domain.DeliveryUnitVerificationInput{
		AssemblyState:        u.AssemblyState,
		AssemblyKind:         u.AssemblyKind,
		HadConflict:          u.HadConflict,
		BaseRevision:         u.BaseRevision,
		AssembledRevision:    u.AssembledRevision,
		MemberCount:          len(unitMembers),
		DirectSingleVerified: directSingleVerified,
		ReviewRequired:       reviewRequired,
		Evidences:            verifications,
	})

	readiness, blocking := computeUnitReadiness(u, unitMembers, verEval, readinessByUnit)
	links := extractUnitConfirmedLinks(deliveries)

	return domain.DeliveryUnitDetail{
		Unit:            u,
		Members:         unitMembers,
		ReviewRequired:  reviewRequired,
		ReadinessState:  readiness,
		BlockingReasons: blocking,
		Verification:    verEval,
		Verifications:   verifications,
		Permissions:     domain.IntersectDeliveryPolicies(projPolicy, unitPolicies),
		Deliveries:      deliveries,
		Links:           links,
	}, nil
}

func computeUnitReadiness(
	u domain.DeliveryUnit,
	members []domain.DeliveryUnitMember,
	verEval domain.DeliveryUnitVerificationEvaluation,
	readinessByUnit map[string]string,
) (string, []string) {
	blocking := []string{}
	hasBlockedMember := false
	hasPendingMember := false
	for _, m := range members {
		switch m.Readiness {
		case domain.DeliveryMemberReadinessBlocked:
			hasBlockedMember = true
			reason := "member request " + m.RequestID + " is blocked"
			if m.BlockedReason != "" {
				reason += " (" + m.BlockedReason + ")"
			}
			blocking = append(blocking, reason)
		case domain.DeliveryMemberReadinessPending:
			hasPendingMember = true
			blocking = append(blocking, "member request "+m.RequestID+" is not yet accepted")
		}
	}
	if hasBlockedMember {
		return domain.DeliveryUnitReadinessBlockedMember, blocking
	}
	if hasPendingMember {
		return domain.DeliveryUnitReadinessWaitingMembers, blocking
	}

	hasBlockedDep := false
	hasWaitingDep := false
	for _, depUnitID := range u.DependsOnUnits {
		depState := readinessByUnit[depUnitID]
		switch depState {
		case domain.DeliveryUnitReadinessBlockedMember, domain.DeliveryUnitReadinessBlockedDependency, domain.DeliveryUnitReadinessConflict:
			hasBlockedDep = true
			blocking = append(blocking, "prerequisite unit "+depUnitID+" is blocked ("+depState+")")
		case domain.DeliveryUnitReadinessReady:
			// Dependency is ready; delivery order is still enforced per-action on Begin.
		default:
			hasWaitingDep = true
			blocking = append(blocking, "prerequisite unit "+depUnitID+" is not ready ("+depState+")")
		}
	}
	if hasBlockedDep {
		return domain.DeliveryUnitReadinessBlockedDependency, blocking
	}
	if u.AssemblyState == domain.DeliveryUnitAssemblyConflict {
		msg := "git assembly conflict"
		if u.ConflictSummary != "" {
			msg += ": " + u.ConflictSummary
		}
		blocking = append(blocking, msg)
		return domain.DeliveryUnitReadinessConflict, blocking
	}
	if hasWaitingDep {
		return domain.DeliveryUnitReadinessWaitingDependency, blocking
	}
	if u.AssemblyState == domain.DeliveryUnitAssemblyPending {
		return domain.DeliveryUnitReadinessReadyToAssemble, blocking
	}
	if !verEval.Satisfied {
		blocking = append(blocking, verEval.MissingReasons...)
		return domain.DeliveryUnitReadinessAwaitingVerification, blocking
	}
	return domain.DeliveryUnitReadinessReady, blocking
}

func extractUnitConfirmedLinks(deliveries []domain.DeliveryUnitDelivery) []domain.DeliveryUnitLink {
	links := []domain.DeliveryUnitLink{}
	for _, d := range deliveries {
		if d.State == domain.RevisionDeliveryStateSucceeded && d.ExternalRef != "" {
			links = append(links, domain.DeliveryUnitLink{
				Action:            d.Action,
				ExternalRef:       d.ExternalRef,
				DeliveryID:        d.ID,
				BaseRevision:      d.BaseRevision,
				AssembledRevision: d.AssembledRevision,
			})
		}
	}
	return links
}

func loadDeliveryGroupTx(ctx context.Context, tx *sql.Tx, groupID string) (domain.DeliveryGroup, error) {
	row := tx.QueryRowContext(ctx, `SELECT seq,id,project_id,selection_kind,goal_id,goal,requested_mode,target_branch,
 decision_state,resolved_strategy,decision_source,decision_agent_label,decision_explanation,decided_at,
 version,created_at,updated_at
 FROM delivery_groups WHERE id=?`, groupID)
	g, err := scanDeliveryGroup(row)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.DeliveryGroup{}, &domain.Error{Code: "not_found", Message: "delivery group not found"}
	}
	return g, err
}

func scanDeliveryGroup(r rowScanner) (domain.DeliveryGroup, error) {
	var g domain.DeliveryGroup
	var selKind, reqMode, strategy, decSource string
	var decidedAt sql.NullString
	err := r.Scan(
		&g.Seq, &g.ID, &g.ProjectID, &selKind, &g.GoalID, &g.Goal, &reqMode, &g.TargetBranch,
		&g.DecisionState, &strategy, &decSource, &g.DecisionAgentLabel, &g.DecisionExplanation, &decidedAt,
		&g.Version, &g.CreatedAt, &g.UpdatedAt,
	)
	if err != nil {
		return domain.DeliveryGroup{}, err
	}
	g.SelectionKind = domain.DeliveryGroupSelectionKind(selKind)
	g.RequestedMode = domain.DeliveryGroupingMode(reqMode)
	g.ResolvedStrategy = domain.DeliveryGroupingStrategy(strategy)
	g.DecisionSource = domain.DeliveryDecisionSource(decSource)
	if decidedAt.Valid {
		v := decidedAt.String
		g.DecidedAt = &v
	}
	return g, nil
}

func loadDeliveryGroupMemberSpecsTx(ctx context.Context, tx *sql.Tx, groupID string) ([]domain.DeliveryGroupMemberSpec, error) {
	rows, err := tx.QueryContext(ctx, `SELECT request_id,depends_on_json
 FROM delivery_group_members WHERE group_id=? ORDER BY position ASC`, groupID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []domain.DeliveryGroupMemberSpec{}
	for rows.Next() {
		var reqID, depsJSON string
		if err := rows.Scan(&reqID, &depsJSON); err != nil {
			return nil, err
		}
		var deps []string
		if err := json.Unmarshal([]byte(depsJSON), &deps); err != nil {
			return nil, err
		}
		out = append(out, domain.DeliveryGroupMemberSpec{
			RequestID: reqID,
			DependsOn: nonNilStrings(deps),
		})
	}
	return out, rows.Err()
}

func loadDeliveryUnitsTx(ctx context.Context, tx *sql.Tx, groupID string) ([]domain.DeliveryUnit, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id,group_id,project_id,unit_key,merge_order,depends_on_units_json,
 target_branch,delivery_branch,base_revision,assembled_revision,assembly_state,assembly_kind,
 had_conflict,conflict_summary,base_changed,version,created_at,updated_at
 FROM delivery_units WHERE group_id=? ORDER BY merge_order ASC, unit_key ASC`, groupID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []domain.DeliveryUnit{}
	for rows.Next() {
		u, err := scanDeliveryUnit(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

func loadDeliveryUnitByIDTx(ctx context.Context, tx *sql.Tx, groupID, unitID string) (domain.DeliveryUnit, error) {
	row := tx.QueryRowContext(ctx, `SELECT id,group_id,project_id,unit_key,merge_order,depends_on_units_json,
 target_branch,delivery_branch,base_revision,assembled_revision,assembly_state,assembly_kind,
 had_conflict,conflict_summary,base_changed,version,created_at,updated_at
 FROM delivery_units WHERE group_id=? AND id=?`, groupID, unitID)
	u, err := scanDeliveryUnit(row)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.DeliveryUnit{}, &domain.Error{Code: "not_found", Message: "delivery unit not found"}
	}
	return u, err
}

func scanDeliveryUnit(r rowScanner) (domain.DeliveryUnit, error) {
	var u domain.DeliveryUnit
	var depsJSON string
	var hadConflict, baseChanged int
	err := r.Scan(
		&u.ID, &u.GroupID, &u.ProjectID, &u.UnitKey, &u.MergeOrder, &depsJSON,
		&u.TargetBranch, &u.DeliveryBranch, &u.BaseRevision, &u.AssembledRevision,
		&u.AssemblyState, &u.AssemblyKind, &hadConflict, &u.ConflictSummary, &baseChanged,
		&u.Version, &u.CreatedAt, &u.UpdatedAt,
	)
	if err != nil {
		return domain.DeliveryUnit{}, err
	}
	var deps []string
	if err := json.Unmarshal([]byte(depsJSON), &deps); err != nil {
		return domain.DeliveryUnit{}, err
	}
	u.DependsOnUnits = nonNilStrings(deps)
	u.HadConflict = hadConflict == 1
	u.BaseChanged = baseChanged == 1
	return u, nil
}

func loadDeliveryUnitMembersTx(ctx context.Context, tx *sql.Tx, unitID string, evalByReq map[string]liveMemberEval) ([]domain.DeliveryUnitMember, error) {
	rows, err := tx.QueryContext(ctx, `SELECT request_id,position,source_base_revision,source_verified_revision,
 source_branch,source_review_required,source_review_id
 FROM delivery_unit_members WHERE unit_id=? ORDER BY position ASC`, unitID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []domain.DeliveryUnitMember{}
	for rows.Next() {
		var m domain.DeliveryUnitMember
		var revReq int
		if err := rows.Scan(
			&m.RequestID, &m.Position, &m.SourceBaseRevision, &m.SourceVerifiedRevision,
			&m.SourceBranch, &revReq, &m.SourceReviewID,
		); err != nil {
			return nil, err
		}
		m.SourceReviewRequired = revReq == 1
		if ev, ok := evalByReq[m.RequestID]; ok {
			m.DependsOn = ev.Status.DependsOn
			m.Readiness = ev.Status.Readiness
			m.BlockedReason = ev.Status.BlockedReason
			if m.SourceBaseRevision == "" {
				m.SourceBaseRevision = ev.Status.BaseRevision
			}
			if m.SourceVerifiedRevision == "" {
				m.SourceVerifiedRevision = ev.Status.VerifiedRevision
			}
			if m.SourceBranch == "" {
				m.SourceBranch = ev.Status.Branch
			}
			if m.SourceReviewID == "" {
				m.SourceReviewID = ev.ReviewID
			}
		} else {
			m.DependsOn = []string{}
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func loadDeliveryUnitVerificationsTx(ctx context.Context, tx *sql.Tx, unitID string) ([]domain.DeliveryUnitVerification, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id,unit_id,base_revision,head_revision,checks_passed,checks_summary,review_passed,review_ref,created_at
 FROM delivery_unit_verifications WHERE unit_id=? ORDER BY seq ASC`, unitID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []domain.DeliveryUnitVerification{}
	for rows.Next() {
		var v domain.DeliveryUnitVerification
		var checksPassed, reviewPassed int
		if err := rows.Scan(
			&v.ID, &v.UnitID, &v.BaseRevision, &v.HeadRevision,
			&checksPassed, &v.ChecksSummary, &reviewPassed, &v.ReviewRef, &v.CreatedAt,
		); err != nil {
			return nil, err
		}
		v.ChecksPassed = checksPassed == 1
		v.ReviewPassed = reviewPassed == 1
		out = append(out, v)
	}
	return out, rows.Err()
}

func loadDeliveryUnitDeliveriesTx(ctx context.Context, tx *sql.Tx, unitID, unitKey string) ([]domain.DeliveryUnitDelivery, error) {
	rows, err := tx.QueryContext(ctx, `SELECT seq,id,group_id,unit_id,project_id,action,target_branch,delivery_branch,
 base_revision,assembled_revision,state,version,attempt_count,active_attempt_id,project_policy_version,
 external_ref,outcome_summary,unknown_reason,failure_reason,resolution,resolution_reason,
 created_at,updated_at,finished_at,resolved_at
 FROM delivery_unit_deliveries WHERE unit_id=? ORDER BY seq ASC`, unitID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []domain.DeliveryUnitDelivery{}
	for rows.Next() {
		d, err := scanDeliveryUnitDelivery(rows, unitKey)
		if err != nil {
			return nil, err
		}
		d.Recovery = domain.BuildDeliveryUnitRecoveryGuide(d)
		out = append(out, d)
	}
	return out, rows.Err()
}
