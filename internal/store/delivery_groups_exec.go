package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

// RecordDeliveryUnitAssemblyInput records the outcome of isolated local Git
// preparation (direct branch, combined branch, rebased branch, or conflict)
// for a single DeliveryUnit.
type RecordDeliveryUnitAssemblyInput struct {
	Actor             string                             `json:"-"`
	ExpectedVersion   int64                              `json:"expected_version"`
	Outcome           domain.DeliveryUnitAssemblyOutcome `json:"outcome"`
	BaseRevision      string                             `json:"base_revision"`
	AssembledRevision string                             `json:"assembled_revision,omitempty"`
	DeliveryBranch    string                             `json:"delivery_branch,omitempty"`
	HadConflict       bool                               `json:"had_conflict,omitempty"`
	ConflictSummary   string                             `json:"conflict_summary,omitempty"`
}

// RecordDeliveryUnitVerificationInput records real project check and optional
// revmux review evidence bound strictly to one exact (base_revision,
// head_revision) pair of an assembled DeliveryUnit.
type RecordDeliveryUnitVerificationInput struct {
	Actor           string `json:"-"`
	ExpectedVersion int64  `json:"expected_version"`
	BaseRevision    string `json:"base_revision"`
	HeadRevision    string `json:"head_revision"`
	ChecksPassed    bool   `json:"checks_passed"`
	ChecksSummary   string `json:"checks_summary"`
	ReviewPassed    bool   `json:"review_passed,omitempty"`
	ReviewRef       string `json:"review_ref,omitempty"`
}

// PrepareDeliveryUnitActionInput validates preconditions for executing one
// external delivery action on a prepared, verified DeliveryUnit.
type PrepareDeliveryUnitActionInput struct {
	Actor                string                `json:"-"`
	GroupID              string                `json:"group_id"`
	UnitID               string                `json:"unit_id"`
	IdempotencyKey       string                `json:"-"`
	Action               domain.DeliveryAction `json:"action"`
	ExpectedBaseRevision string                `json:"base_revision"`
	ExpectedRevision     string                `json:"assembled_revision"`
}

// DeliveryUnitDeliveryPlan carries verified database preconditions into live
// Git verification and locked dispatch for a DeliveryUnit.
type DeliveryUnitDeliveryPlan struct {
	Replay      *Result
	Group       domain.DeliveryGroup
	UnitDetail  domain.DeliveryUnitDetail
	ProjectRoot string
	Action      domain.DeliveryAction
}

// BeginDeliveryUnitActionInput re-verifies all preconditions and commits a
// write-ahead in_progress unit delivery claim before calling any external
// delivery target.
type BeginDeliveryUnitActionInput struct {
	Actor                string
	GroupID              string
	UnitID               string
	IdempotencyKey       string
	Action               domain.DeliveryAction
	ExpectedBaseRevision string
	ExpectedRevision     string
}

// ClaimedDeliveryUnitDelivery is the committed write-ahead claim returned
// before external target invocation for a DeliveryUnit.
type ClaimedDeliveryUnitDelivery struct {
	Replay     *Result
	Delivery   domain.DeliveryUnitDelivery
	Attempt    domain.DeliveryUnitDeliveryAttempt
	UnitDetail domain.DeliveryUnitDetail
}

// DeliveryUnitMemberSource pairs one unit member request with its durable
// workspace binding and closed verified revision/cards for live Git checks.
type DeliveryUnitMemberSource struct {
	RequestID        string
	Workspace        RequestWorkspace
	HasWorkspace     bool
	VerifiedRevision string
	Cards            []domain.VerifiedCard
}

// DeliveryUnitSources provides a consistent read-only snapshot of a delivery
// group, one target unit, its project root, and each member's verified source
// workspace metadata for isolated Git assembly and verification.
type DeliveryUnitSources struct {
	GroupDetail domain.DeliveryGroupDetail
	UnitDetail  domain.DeliveryUnitDetail
	ProjectRoot string
	Members     []DeliveryUnitMemberSource
}

// ResolveDeliveryUnitDeliveryInput records an owner's explicit reconciliation of
// an unknown unit delivery outcome after verifying external state.
type ResolveDeliveryUnitDeliveryInput struct {
	Actor           string `json:"-"`
	ExpectedVersion int64  `json:"expected_version"`
	Resolution      string `json:"resolution"`
	Reason          string `json:"reason"`
	ExternalRef     string `json:"external_ref,omitempty"`
}

func validateRecordAssemblyInput(groupID, unitID, key string, in RecordDeliveryUnitAssemblyInput) error {
	if err := domain.AuthorizeDeliveryGroupActor(in.Actor); err != nil {
		return err
	}
	if !observerUUID(groupID) || !observerUUID(unitID) || !observerUUID(key) {
		return domain.Invalid("canonical group, unit, and idempotency UUIDs required")
	}
	if in.ExpectedVersion < 1 {
		return domain.Invalid("positive expected_version required")
	}
	if !domain.ValidDeliveryUnitAssemblyOutcome(in.Outcome) {
		return domain.Invalid("outcome must be assembled or conflict")
	}
	if !validRevision(in.BaseRevision) {
		return domain.Invalid("canonical base_revision SHA required")
	}
	if in.Outcome == domain.DeliveryUnitAssemblyOutcomeConflict {
		if in.AssembledRevision != "" {
			return domain.Invalid("assembled_revision must be empty when outcome is conflict")
		}
		if !validResultText(in.ConflictSummary, 1024, true) {
			return domain.Invalid("non-empty conflict_summary required when outcome is conflict")
		}
		if in.DeliveryBranch != "" && !domain.ValidDeliveryBranchName(in.DeliveryBranch) {
			return domain.Invalid("invalid delivery_branch name")
		}
		return nil
	}
	if !validRevision(in.AssembledRevision) {
		return domain.Invalid("canonical assembled_revision SHA required")
	}
	if !domain.ValidDeliveryBranchName(in.DeliveryBranch) {
		return domain.Invalid("valid delivery_branch name required")
	}
	if !validResultText(in.ConflictSummary, 1024, false) {
		return domain.Invalid("invalid conflict_summary")
	}
	return nil
}

// RecordDeliveryUnitAssembly persists the result of local Git preparation for
// a unit, snapshotting each member request's verified provenance and
// determining whether fresh verification is required for (base_revision,
// assembled_revision).
func (s *Store) RecordDeliveryUnitAssembly(ctx context.Context, groupID, unitID, key string, in RecordDeliveryUnitAssemblyInput) (Result, error) {
	if err := validateRecordAssemblyInput(groupID, unitID, key, in); err != nil {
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

	m := Mutation{
		Key:    key,
		Method: deliveryGroupMethod,
		Path:   "/acp/v1/delivery-groups/" + groupID + "/units/" + unitID + "/assembly",
		Hash:   observerHash(in),
	}
	if replay, found, err := resultReplay(ctx, tx, m, false); err != nil || found {
		if err != nil {
			return Result{}, err
		}
		return replay, tx.Commit()
	}

	unit, err := loadDeliveryUnitByIDTx(ctx, tx, groupID, unitID)
	if err != nil {
		return Result{}, err
	}
	if err := ensureWritableProjectTx(ctx, tx, unit.ProjectID); err != nil {
		return Result{}, err
	}
	if err := domain.CheckVersion(in.ExpectedVersion, unit.Version); err != nil {
		return Result{}, err
	}
	if err := ensureUnitMutableForAssemblyTx(ctx, tx, unitID); err != nil {
		return Result{}, err
	}

	projReviewMode, err := projectReviewModeTx(ctx, tx, unit.ProjectID)
	if err != nil {
		return Result{}, err
	}
	memberEvals, err := loadAndRequireReadyUnitMembersTx(ctx, tx, groupID, unitID, unit.ProjectID, projReviewMode)
	if err != nil {
		return Result{}, err
	}

	if err := snapshotUnitMemberProvenanceTx(ctx, tx, unitID, memberEvals); err != nil {
		return Result{}, err
	}

	assemblyState, assemblyKind, hadConflict, baseChanged := classifyUnitAssembly(unit, memberEvals, in)
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if _, err := tx.ExecContext(ctx, `UPDATE delivery_units
 SET delivery_branch=?, base_revision=?, assembled_revision=?, assembly_state=?, assembly_kind=?,
     had_conflict=?, conflict_summary=?, base_changed=?, version=version+1, updated_at=?
 WHERE id=? AND group_id=? AND version=?`,
		in.DeliveryBranch, in.BaseRevision, in.AssembledRevision, assemblyState, assemblyKind,
		boolToInt(hadConflict), in.ConflictSummary, boolToInt(baseChanged), now,
		unitID, groupID, unit.Version); err != nil {
		return Result{}, err
	}

	groupDetail, err := loadDeliveryGroupDetailTx(ctx, tx, groupID)
	if err != nil {
		return Result{}, err
	}
	unitDetail, ok := findUnitInGroupDetail(groupDetail, unitID)
	if !ok {
		return Result{}, &domain.Error{Code: "not_found", Message: "delivery unit not found"}
	}
	return commitDeliveryGroupReceiptTx(ctx, tx, m, 200, unitDetail)
}

func ensureUnitMutableForAssemblyTx(ctx context.Context, tx *sql.Tx, unitID string) error {
	var state string
	err := tx.QueryRowContext(ctx, `SELECT state FROM delivery_unit_deliveries
 WHERE unit_id=? AND state IN ('in_progress','unknown','succeeded') LIMIT 1`, unitID).Scan(&state)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return domain.Conflict("cannot re-assemble delivery unit with " + state + " delivery")
}

func loadAndRequireReadyUnitMembersTx(
	ctx context.Context,
	tx *sql.Tx,
	groupID, unitID, projectID string,
	projReviewMode domain.ReviewMode,
) ([]liveMemberEval, error) {
	specs, err := loadDeliveryGroupMemberSpecsTx(ctx, tx, groupID)
	if err != nil {
		return nil, err
	}
	specByReq := make(map[string]domain.DeliveryGroupMemberSpec, len(specs))
	for _, s := range specs {
		specByReq[s.RequestID] = s
	}

	rows, err := tx.QueryContext(ctx, "SELECT request_id FROM delivery_unit_members WHERE unit_id=? ORDER BY position ASC", unitID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var reqIDs []string
	for rows.Next() {
		var rid string
		if err := rows.Scan(&rid); err != nil {
			return nil, err
		}
		reqIDs = append(reqIDs, rid)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(reqIDs) == 0 {
		return nil, domain.Conflict("delivery unit has no members")
	}

	evals := make([]liveMemberEval, 0, len(reqIDs))
	for _, rid := range reqIDs {
		ev, err := evaluateLiveGroupMemberTx(ctx, tx, projectID, projReviewMode, specByReq[rid])
		if err != nil {
			return nil, err
		}
		if ev.Status.Readiness != domain.DeliveryMemberReadinessReady {
			msg := "cannot assemble delivery unit while member request " + rid + " is " + ev.Status.Readiness
			if ev.Status.BlockedReason != "" {
				msg += " (" + ev.Status.BlockedReason + ")"
			}
			return nil, domain.Conflict(msg)
		}
		evals = append(evals, ev)
	}
	return evals, nil
}

func snapshotUnitMemberProvenanceTx(ctx context.Context, tx *sql.Tx, unitID string, evals []liveMemberEval) error {
	for _, ev := range evals {
		if _, err := tx.ExecContext(ctx, `UPDATE delivery_unit_members
 SET source_base_revision=?, source_verified_revision=?, source_branch=?,
     source_review_required=CASE WHEN source_review_required=1 OR ?=1 THEN 1 ELSE 0 END,
     source_review_id=?
 WHERE unit_id=? AND request_id=?`,
			ev.Status.BaseRevision, ev.Status.VerifiedRevision, ev.Status.Branch,
			boolToInt(ev.Status.ReviewRequired), ev.ReviewID,
			unitID, ev.Status.RequestID); err != nil {
			return err
		}
	}
	return nil
}

func classifyUnitAssembly(
	prev domain.DeliveryUnit,
	members []liveMemberEval,
	in RecordDeliveryUnitAssemblyInput,
) (assemblyState, assemblyKind string, hadConflict, baseChanged bool) {
	baseChanged = prev.BaseRevision != "" && prev.BaseRevision != in.BaseRevision
	for _, m := range members {
		if m.Status.BaseRevision != in.BaseRevision {
			baseChanged = true
		}
	}
	if in.Outcome == domain.DeliveryUnitAssemblyOutcomeConflict {
		return domain.DeliveryUnitAssemblyConflict, "", true, baseChanged
	}
	hadConflict = in.HadConflict
	isDirect := len(members) == 1 &&
		!hadConflict &&
		members[0].Status.BaseRevision == in.BaseRevision &&
		members[0].Status.VerifiedRevision == in.AssembledRevision
	switch {
	case isDirect:
		return domain.DeliveryUnitAssemblyAssembled, domain.DeliveryUnitAssemblyKindDirectRequest, false, baseChanged
	case hadConflict:
		return domain.DeliveryUnitAssemblyAssembled, domain.DeliveryUnitAssemblyKindConflictResolved, true, baseChanged
	case len(members) > 1:
		return domain.DeliveryUnitAssemblyAssembled, domain.DeliveryUnitAssemblyKindCombined, false, baseChanged
	default:
		return domain.DeliveryUnitAssemblyAssembled, domain.DeliveryUnitAssemblyKindRebased, false, baseChanged
	}
}

func validateRecordVerificationInput(groupID, unitID, key string, in RecordDeliveryUnitVerificationInput) error {
	if err := domain.AuthorizeDeliveryGroupActor(in.Actor); err != nil {
		return err
	}
	if !observerUUID(groupID) || !observerUUID(unitID) || !observerUUID(key) {
		return domain.Invalid("canonical group, unit, and idempotency UUIDs required")
	}
	if in.ExpectedVersion < 1 {
		return domain.Invalid("positive expected_version required")
	}
	if !validRevision(in.BaseRevision) || !validRevision(in.HeadRevision) {
		return domain.Invalid("canonical base_revision and head_revision SHAs required")
	}
	if !validResultText(in.ChecksSummary, 1024, true) {
		return domain.Invalid("non-empty checks_summary required")
	}
	if !domain.ValidDeliveryExternalRef(in.ReviewRef) {
		return domain.Invalid("invalid review_ref")
	}
	if in.ReviewPassed && in.ReviewRef == "" {
		return domain.Invalid("review_ref is required when review_passed is true")
	}
	return nil
}

// RecordDeliveryUnitVerification persists real check/review evidence bound
// strictly to an assembled unit's exact (base_revision, assembled_revision).
// Evidence for a different base or head SHA is rejected.
func (s *Store) RecordDeliveryUnitVerification(ctx context.Context, groupID, unitID, key string, in RecordDeliveryUnitVerificationInput) (Result, error) {
	if err := validateRecordVerificationInput(groupID, unitID, key, in); err != nil {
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

	m := Mutation{
		Key:    key,
		Method: deliveryGroupMethod,
		Path:   "/acp/v1/delivery-groups/" + groupID + "/units/" + unitID + "/verifications",
		Hash:   observerHash(in),
	}
	if replay, found, err := resultReplay(ctx, tx, m, false); err != nil || found {
		if err != nil {
			return Result{}, err
		}
		return replay, tx.Commit()
	}

	unit, err := loadDeliveryUnitByIDTx(ctx, tx, groupID, unitID)
	if err != nil {
		return Result{}, err
	}
	if err := ensureWritableProjectTx(ctx, tx, unit.ProjectID); err != nil {
		return Result{}, err
	}
	if err := domain.CheckVersion(in.ExpectedVersion, unit.Version); err != nil {
		return Result{}, err
	}
	if unit.AssemblyState != domain.DeliveryUnitAssemblyAssembled {
		return Result{}, domain.Conflict("delivery unit must be assembled before recording verification")
	}
	if unit.BaseRevision != in.BaseRevision || unit.AssembledRevision != in.HeadRevision {
		return Result{}, domain.Conflict("verification evidence does not match unit base_revision and assembled_revision")
	}

	now := time.Now().UTC().Format(time.RFC3339Nano)
	verID := uuid.NewV4().String()
	if _, err := tx.ExecContext(ctx, `INSERT INTO delivery_unit_verifications(
 id,unit_id,base_revision,head_revision,checks_passed,checks_summary,review_passed,review_ref,created_at
) VALUES(?,?,?,?,?,?,?,?,?)`,
		verID, unitID, in.BaseRevision, in.HeadRevision,
		boolToInt(in.ChecksPassed), in.ChecksSummary, boolToInt(in.ReviewPassed), in.ReviewRef, now); err != nil {
		return Result{}, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE delivery_units SET version=version+1, updated_at=?
 WHERE id=? AND group_id=? AND version=?`, now, unitID, groupID, unit.Version); err != nil {
		return Result{}, err
	}

	groupDetail, err := loadDeliveryGroupDetailTx(ctx, tx, groupID)
	if err != nil {
		return Result{}, err
	}
	unitDetail, ok := findUnitInGroupDetail(groupDetail, unitID)
	if !ok {
		return Result{}, &domain.Error{Code: "not_found", Message: "delivery unit not found"}
	}
	return commitDeliveryGroupReceiptTx(ctx, tx, m, 200, unitDetail)
}

func validateUnitActionIDs(actor, groupID, unitID, key string, action domain.DeliveryAction, baseRev, headRev string) error {
	if err := domain.AuthorizeDeliveryGroupActor(actor); err != nil {
		return err
	}
	if !observerUUID(groupID) || !observerUUID(unitID) || !observerUUID(key) {
		return domain.Invalid("canonical group, unit, and idempotency UUIDs required")
	}
	if !domain.ValidDeliveryAction(action) {
		return domain.Invalid("unsupported delivery action")
	}
	if !validRevision(baseRev) || !validRevision(headRev) {
		return domain.Invalid("canonical base_revision and assembled_revision SHAs required")
	}
	return nil
}

func deliveryUnitActionMutation(groupID, unitID, key string, action domain.DeliveryAction, baseRev, headRev string) Mutation {
	return Mutation{
		Key:    key,
		Method: deliveryUnitActionMethod,
		Path:   "/acp/v1/delivery-groups/" + groupID + "/units/" + unitID + "/deliveries",
		Hash: observerHash(struct {
			GroupID           string                `json:"group_id"`
			UnitID            string                `json:"unit_id"`
			Action            domain.DeliveryAction `json:"action"`
			BaseRevision      string                `json:"base_revision"`
			AssembledRevision string                `json:"assembled_revision"`
		}{GroupID: groupID, UnitID: unitID, Action: action, BaseRevision: baseRev, AssembledRevision: headRev}),
	}
}

func checkUnitDeliveryIdempotencyTx(ctx context.Context, tx *sql.Tx, m Mutation) (Result, bool, error) {
	replay, found, err := resultReplay(ctx, tx, m, false)
	if err != nil || found {
		return replay, found, err
	}
	var reqPath, reqHash, state string
	err = tx.QueryRowContext(ctx, "SELECT request_path,request_hash,state FROM delivery_unit_deliveries WHERE idempotency_key=?", m.Key).Scan(&reqPath, &reqHash, &state)
	if errors.Is(err, sql.ErrNoRows) {
		return Result{}, false, nil
	}
	if err != nil {
		return Result{}, false, err
	}
	if reqPath != m.Path || reqHash != m.Hash {
		return Result{}, false, domain.Conflict("idempotency key reused for a different request")
	}
	if state == domain.RevisionDeliveryStateInProgress {
		return Result{}, false, domain.Conflict("delivery unit action is already in progress")
	}
	return Result{}, false, domain.Conflict("idempotency key already used")
}

// PrepareDeliveryUnitAction validates idempotency, live policy intersection,
// exact verification evidence, dependency order, and absence of blocking/
// unknown/completed unit deliveries before acquiring Git locks or calling a
// delivery target.
func (s *Store) PrepareDeliveryUnitAction(ctx context.Context, in PrepareDeliveryUnitActionInput) (DeliveryUnitDeliveryPlan, error) {
	if err := validateUnitActionIDs(in.Actor, in.GroupID, in.UnitID, in.IdempotencyKey, in.Action, in.ExpectedBaseRevision, in.ExpectedRevision); err != nil {
		return DeliveryUnitDeliveryPlan{}, err
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return DeliveryUnitDeliveryPlan{}, err
	}
	defer func() { _ = tx.Rollback() }()

	m := deliveryUnitActionMutation(in.GroupID, in.UnitID, in.IdempotencyKey, in.Action, in.ExpectedBaseRevision, in.ExpectedRevision)
	if replay, found, err := checkUnitDeliveryIdempotencyTx(ctx, tx, m); err != nil {
		return DeliveryUnitDeliveryPlan{}, err
	} else if found {
		return DeliveryUnitDeliveryPlan{Replay: &replay}, tx.Commit()
	}

	plan, err := validateDeliveryUnitActionPreconditionsTx(ctx, tx, in.GroupID, in.UnitID, in.Action, in.ExpectedBaseRevision, in.ExpectedRevision)
	if err != nil {
		return DeliveryUnitDeliveryPlan{}, err
	}
	return plan, tx.Commit()
}

// BeginDeliveryUnitAction re-checks every delivery-unit precondition inside an
// immediate SQLite transaction (expected to be called under
// Store.WithDeliveryPolicyLock) and atomically persists an in_progress claim
// and global mutation_receipts reservation before target I/O.
func (s *Store) BeginDeliveryUnitAction(ctx context.Context, in BeginDeliveryUnitActionInput) (ClaimedDeliveryUnitDelivery, error) {
	if err := validateUnitActionIDs(in.Actor, in.GroupID, in.UnitID, in.IdempotencyKey, in.Action, in.ExpectedBaseRevision, in.ExpectedRevision); err != nil {
		return ClaimedDeliveryUnitDelivery{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return ClaimedDeliveryUnitDelivery{}, err
	}
	defer func() { _ = tx.Rollback() }()

	m := deliveryUnitActionMutation(in.GroupID, in.UnitID, in.IdempotencyKey, in.Action, in.ExpectedBaseRevision, in.ExpectedRevision)
	if replay, found, err := checkUnitDeliveryIdempotencyTx(ctx, tx, m); err != nil {
		return ClaimedDeliveryUnitDelivery{}, err
	} else if found {
		return ClaimedDeliveryUnitDelivery{Replay: &replay}, tx.Commit()
	}

	plan, err := validateDeliveryUnitActionPreconditionsTx(ctx, tx, in.GroupID, in.UnitID, in.Action, in.ExpectedBaseRevision, in.ExpectedRevision)
	if err != nil {
		return ClaimedDeliveryUnitDelivery{}, err
	}

	now := time.Now().UTC().Format(time.RFC3339Nano)
	deliveryID := uuid.NewV4().String()
	attemptID := uuid.NewV4().String()
	u := plan.UnitDetail.Unit

	res, err := tx.ExecContext(ctx, `INSERT INTO delivery_unit_deliveries(
 id,group_id,unit_id,project_id,idempotency_key,request_path,request_hash,action,
 target_branch,delivery_branch,base_revision,assembled_revision,
 state,version,attempt_count,active_attempt_id,project_policy_version,created_at,updated_at
) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,'in_progress',1,1,?,?,?,?)`,
		deliveryID, u.GroupID, u.ID, u.ProjectID, m.Key, m.Path, m.Hash, string(in.Action),
		u.TargetBranch, u.DeliveryBranch, u.BaseRevision, u.AssembledRevision,
		attemptID, plan.UnitDetail.Permissions.ProjectPolicyVersion, now, now)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return ClaimedDeliveryUnitDelivery{}, domain.Conflict("delivery action already active, unknown, or completed for this delivery unit")
		}
		return ClaimedDeliveryUnitDelivery{}, err
	}
	seq, err := res.LastInsertId()
	if err != nil {
		return ClaimedDeliveryUnitDelivery{}, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO delivery_unit_delivery_attempts(
 id,delivery_id,attempt_number,state,started_at
) VALUES(?,?,1,'in_progress',?)`, attemptID, deliveryID, now); err != nil {
		return ClaimedDeliveryUnitDelivery{}, err
	}
	if err := reserveUnitDeliveryOutcomeReceiptTx(ctx, tx, m, deliveryID); err != nil {
		return ClaimedDeliveryUnitDelivery{}, err
	}

	delivery := domain.DeliveryUnitDelivery{
		Seq:                  seq,
		ID:                   deliveryID,
		GroupID:              u.GroupID,
		UnitID:               u.ID,
		UnitKey:              u.UnitKey,
		ProjectID:            u.ProjectID,
		Action:               in.Action,
		TargetBranch:         u.TargetBranch,
		DeliveryBranch:       u.DeliveryBranch,
		BaseRevision:         u.BaseRevision,
		AssembledRevision:    u.AssembledRevision,
		State:                domain.RevisionDeliveryStateInProgress,
		Version:              1,
		AttemptCount:         1,
		ActiveAttemptID:      attemptID,
		ProjectPolicyVersion: plan.UnitDetail.Permissions.ProjectPolicyVersion,
		CreatedAt:            now,
		UpdatedAt:            now,
	}
	delivery.Recovery = domain.BuildDeliveryUnitRecoveryGuide(delivery)
	attempt := domain.DeliveryUnitDeliveryAttempt{
		ID:            attemptID,
		DeliveryID:    deliveryID,
		AttemptNumber: 1,
		State:         domain.RevisionDeliveryStateInProgress,
		StartedAt:     now,
	}
	if err := tx.Commit(); err != nil {
		return ClaimedDeliveryUnitDelivery{}, err
	}
	return ClaimedDeliveryUnitDelivery{
		Delivery:   delivery,
		Attempt:    attempt,
		UnitDetail: plan.UnitDetail,
	}, nil
}

// FinishDeliveryUnitAction records the observed outcome of a fenced in_progress
// unit delivery attempt and atomically persists its idempotency receipt.
func (s *Store) FinishDeliveryUnitAction(ctx context.Context, deliveryID, attemptID string, in FinishRevisionDeliveryInput) (domain.DeliveryUnitDelivery, error) {
	if !observerUUID(deliveryID) || !observerUUID(attemptID) {
		return domain.DeliveryUnitDelivery{}, domain.Invalid("canonical delivery and attempt UUIDs required")
	}
	if in.State != domain.RevisionDeliveryStateSucceeded &&
		in.State != domain.RevisionDeliveryStateUnknown &&
		in.State != domain.RevisionDeliveryStateNotApplied {
		return domain.DeliveryUnitDelivery{}, domain.Invalid("invalid delivery finish state")
	}
	if !domain.ValidDeliveryExternalRef(in.ExternalRef) {
		return domain.DeliveryUnitDelivery{}, domain.Invalid("invalid external reference")
	}
	if !validResultText(in.OutcomeSummary, 1024, false) || !validResultText(in.FailureReason, 512, false) || !validResultText(in.UnknownReason, 128, false) {
		return domain.DeliveryUnitDelivery{}, domain.Invalid("invalid delivery outcome metadata")
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.DeliveryUnitDelivery{}, err
	}
	defer func() { _ = tx.Rollback() }()

	current, err := loadDeliveryUnitDeliveryByIDTx(ctx, tx, deliveryID)
	if err != nil {
		return domain.DeliveryUnitDelivery{}, err
	}
	if current.State != domain.RevisionDeliveryStateInProgress || current.ActiveAttemptID != attemptID {
		return domain.DeliveryUnitDelivery{}, domain.Conflict("delivery unit attempt is no longer active")
	}

	now := time.Now().UTC().Format(time.RFC3339Nano)
	if _, err := tx.ExecContext(ctx, `UPDATE delivery_unit_delivery_attempts
 SET state=?, external_ref=?, failure_reason=?, unknown_reason=?, finished_at=?
 WHERE id=? AND delivery_id=? AND state='in_progress'`,
		in.State, in.ExternalRef, in.FailureReason, in.UnknownReason, now, attemptID, deliveryID); err != nil {
		return domain.DeliveryUnitDelivery{}, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE delivery_unit_deliveries
 SET state=?, active_attempt_id='', external_ref=?, outcome_summary=?, failure_reason=?, unknown_reason=?,
     version=version+1, updated_at=?, finished_at=?
 WHERE id=? AND state='in_progress' AND active_attempt_id=?`,
		in.State, in.ExternalRef, in.OutcomeSummary, in.FailureReason, in.UnknownReason,
		now, now, deliveryID, attemptID); err != nil {
		return domain.DeliveryUnitDelivery{}, err
	}

	updated, err := loadDeliveryUnitDeliveryByIDTx(ctx, tx, deliveryID)
	if err != nil {
		return domain.DeliveryUnitDelivery{}, err
	}
	if err := saveUnitDeliveryOutcomeReceiptTx(ctx, tx, deliveryID, updated); err != nil {
		return domain.DeliveryUnitDelivery{}, err
	}
	return updated, tx.Commit()
}

// RecoverDeliveryUnitDeliveries transitions any interrupted in_progress unit
// deliveries into unknown/daemon_restart on daemon startup without blind
// retries, preserving idempotency receipts across restart.
func (s *Store) RecoverDeliveryUnitDeliveries(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	exists, err := hasTable(ctx, tx, "delivery_unit_deliveries")
	if err != nil || !exists {
		return err
	}
	ids, err := loadInProgressUnitDeliveryIDsTx(ctx, tx)
	if err != nil || len(ids) == 0 {
		if err != nil {
			return err
		}
		return tx.Commit()
	}

	now := time.Now().UTC().Format(time.RFC3339Nano)
	if _, err := tx.ExecContext(ctx, `UPDATE delivery_unit_delivery_attempts
 SET state='unknown', unknown_reason=?, finished_at=?
 WHERE state='in_progress'`, domain.RevisionDeliveryUnknownDaemonRestart, now); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE delivery_unit_deliveries
 SET state='unknown', active_attempt_id='', unknown_reason=?, version=version+1, updated_at=?, finished_at=?
 WHERE state='in_progress'`, domain.RevisionDeliveryUnknownDaemonRestart, now, now); err != nil {
		return err
	}
	for _, id := range ids {
		updated, err := loadDeliveryUnitDeliveryByIDTx(ctx, tx, id)
		if err != nil {
			return err
		}
		if err := saveUnitDeliveryOutcomeReceiptTx(ctx, tx, id, updated); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func validateResolveUnitDeliveryInput(groupID, unitID, deliveryID, key string, in ResolveDeliveryUnitDeliveryInput) error {
	if err := domain.AuthorizeDeliveryGroupActor(in.Actor); err != nil {
		return err
	}
	if !observerUUID(groupID) || !observerUUID(unitID) || !observerUUID(deliveryID) || !observerUUID(key) {
		return domain.Invalid("canonical group, unit, delivery, and idempotency UUIDs required")
	}
	if in.ExpectedVersion < 1 {
		return domain.Invalid("positive expected_version required")
	}
	if !domain.ValidRevisionDeliveryResolution(in.Resolution) {
		return domain.Invalid("invalid delivery resolution action")
	}
	if !validResultText(in.Reason, 1024, true) {
		return domain.Invalid("non-empty resolution reason required")
	}
	if !domain.ValidDeliveryExternalRef(in.ExternalRef) {
		return domain.Invalid("invalid external reference")
	}
	if in.Resolution == domain.RevisionDeliveryResolveConfirmNotApplied && in.ExternalRef != "" {
		return domain.Invalid("external_ref is only allowed for confirm_succeeded")
	}
	return nil
}

// ResolveDeliveryUnitDelivery records an owner's manual reconciliation of an
// unknown unit delivery outcome after inspecting external state.
func (s *Store) ResolveDeliveryUnitDelivery(ctx context.Context, groupID, unitID, deliveryID, key string, in ResolveDeliveryUnitDeliveryInput) (Result, error) {
	if err := validateResolveUnitDeliveryInput(groupID, unitID, deliveryID, key, in); err != nil {
		return Result{}, err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = tx.Rollback() }()

	m := Mutation{
		Key:    key,
		Method: deliveryUnitActionMethod,
		Path:   "/acp/v1/delivery-groups/" + groupID + "/units/" + unitID + "/deliveries/" + deliveryID + "/resolve",
		Hash:   observerHash(in),
	}
	if replay, found, err := resultReplay(ctx, tx, m, false); err != nil || found {
		if err != nil {
			return Result{}, err
		}
		return replay, tx.Commit()
	}

	current, err := loadDeliveryUnitDeliveryTx(ctx, tx, groupID, unitID, deliveryID)
	if err != nil {
		return Result{}, err
	}
	if err := domain.CheckVersion(in.ExpectedVersion, current.Version); err != nil {
		return Result{}, err
	}
	if current.State != domain.RevisionDeliveryStateUnknown {
		return Result{}, domain.Conflict("only unknown unit deliveries can be reconciled")
	}

	nextState := domain.RevisionDeliveryStateSucceeded
	extRef := current.ExternalRef
	if in.ExternalRef != "" {
		extRef = in.ExternalRef
	}
	if in.Resolution == domain.RevisionDeliveryResolveConfirmNotApplied {
		nextState = domain.RevisionDeliveryStateNotApplied
		extRef = ""
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if _, err := tx.ExecContext(ctx, `UPDATE delivery_unit_delivery_attempts
 SET state=?, external_ref=?, resolution=?, resolved_at=?
 WHERE delivery_id=? AND state='unknown'`, nextState, extRef, in.Resolution, now, deliveryID); err != nil {
		return Result{}, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE delivery_unit_deliveries
 SET state=?, external_ref=?, resolution=?, resolution_reason=?, resolved_at=?, version=version+1, updated_at=?
 WHERE id=? AND version=?`,
		nextState, extRef, in.Resolution, in.Reason, now, now, deliveryID, current.Version); err != nil {
		return Result{}, err
	}

	updated, err := loadDeliveryUnitDeliveryTx(ctx, tx, groupID, unitID, deliveryID)
	if err != nil {
		return Result{}, err
	}
	return commitDeliveryGroupReceiptTx(ctx, tx, m, 200, updated)
}

func validateDeliveryUnitActionPreconditionsTx(
	ctx context.Context,
	tx *sql.Tx,
	groupID, unitID string,
	action domain.DeliveryAction,
	expectedBase, expectedHead string,
) (DeliveryUnitDeliveryPlan, error) {
	groupDetail, err := loadDeliveryGroupDetailTx(ctx, tx, groupID)
	if err != nil {
		return DeliveryUnitDeliveryPlan{}, err
	}
	if err := ensureWritableProjectTx(ctx, tx, groupDetail.Group.ProjectID); err != nil {
		return DeliveryUnitDeliveryPlan{}, err
	}
	if groupDetail.Group.DecisionState == domain.DeliveryGroupDecisionAwaiting {
		return DeliveryUnitDeliveryPlan{}, domain.Conflict("auto delivery group requires an explained grouping decision before delivery")
	}
	if !groupDetail.ModeAllowedNow {
		return DeliveryUnitDeliveryPlan{}, domain.Conflict("delivery group mode is disallowed by current project grouping policy")
	}

	unitDetail, ok := findUnitInGroupDetail(groupDetail, unitID)
	if !ok {
		return DeliveryUnitDeliveryPlan{}, &domain.Error{Code: "not_found", Message: "delivery unit not found"}
	}
	if err := validateUnitDeliveryReadinessAndPolicyTx(ctx, tx, groupDetail, unitDetail, action, expectedBase, expectedHead); err != nil {
		return DeliveryUnitDeliveryPlan{}, err
	}

	var projectRoot string
	if err := tx.QueryRowContext(ctx, "SELECT root_path FROM projects WHERE id=?", groupDetail.Group.ProjectID).Scan(&projectRoot); err != nil {
		return DeliveryUnitDeliveryPlan{}, err
	}
	return DeliveryUnitDeliveryPlan{
		Group:       groupDetail.Group,
		UnitDetail:  unitDetail,
		ProjectRoot: projectRoot,
		Action:      action,
	}, nil
}

func validateUnitDeliveryReadinessAndPolicyTx(
	ctx context.Context,
	tx *sql.Tx,
	groupDetail domain.DeliveryGroupDetail,
	unitDetail domain.DeliveryUnitDetail,
	action domain.DeliveryAction,
	expectedBase, expectedHead string,
) error {
	if !unitDetail.Permissions.Effective.Allows(action) {
		return &domain.Error{
			Code:    "forbidden",
			Message: "delivery action is disallowed by current effective policy for this delivery unit",
		}
	}
	u := unitDetail.Unit
	if u.AssemblyState != domain.DeliveryUnitAssemblyAssembled || u.DeliveryBranch == "" {
		return domain.Conflict("delivery unit is not assembled")
	}
	if u.BaseRevision != expectedBase || u.AssembledRevision != expectedHead {
		return domain.Conflict("requested base_revision or assembled_revision does not match current delivery unit")
	}
	for _, member := range unitDetail.Members {
		if member.Readiness != domain.DeliveryMemberReadinessReady {
			return domain.Conflict("member request " + member.RequestID + " is not ready for delivery")
		}
	}
	if !unitDetail.Verification.Satisfied {
		return domain.Conflict("delivery unit requires fresh verification for current base_revision and assembled_revision")
	}
	if unitDetail.ReadinessState != domain.DeliveryUnitReadinessReady {
		return domain.Conflict("delivery unit is not ready (" + unitDetail.ReadinessState + ")")
	}
	if err := ensurePrerequisiteUnitsDeliveredTx(ctx, tx, groupDetail, u.DependsOnUnits, action); err != nil {
		return err
	}
	return ensureNoBlockingUnitDeliveryTx(ctx, tx, u.ID, action)
}

func ensurePrerequisiteUnitsDeliveredTx(ctx context.Context, tx *sql.Tx, groupDetail domain.DeliveryGroupDetail, depUnitIDs []string, action domain.DeliveryAction) error {
	for _, depID := range depUnitIDs {
		depUnit, ok := findUnitInGroupDetail(groupDetail, depID)
		if !ok {
			return domain.Conflict("prerequisite delivery unit " + depID + " not found")
		}
		if depUnit.ReadinessState != domain.DeliveryUnitReadinessReady || !depUnit.Verification.Satisfied {
			return domain.Conflict("prerequisite delivery unit " + depID + " is not currently ready (" + depUnit.ReadinessState + ")")
		}
		var done bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(
 SELECT 1 FROM delivery_unit_deliveries
 WHERE unit_id=? AND action=? AND state='succeeded' AND base_revision=? AND assembled_revision=?
)`, depID, string(action), depUnit.Unit.BaseRevision, depUnit.Unit.AssembledRevision).Scan(&done); err != nil {
			return err
		}
		if !done {
			return domain.Conflict("prerequisite delivery unit " + depID + " must complete " + string(action) + " first")
		}
	}
	return nil
}

func ensureNoBlockingUnitDeliveryTx(ctx context.Context, tx *sql.Tx, unitID string, action domain.DeliveryAction) error {
	var state string
	err := tx.QueryRowContext(ctx, `SELECT state FROM delivery_unit_deliveries
 WHERE unit_id=? AND action=? AND state IN ('in_progress','unknown','succeeded')
 LIMIT 1`, unitID, string(action)).Scan(&state)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	switch state {
	case domain.RevisionDeliveryStateSucceeded:
		return domain.Conflict("delivery action already completed for this delivery unit")
	case domain.RevisionDeliveryStateUnknown:
		return domain.Conflict("delivery unit outcome is unknown and requires owner reconciliation before any retry")
	default:
		return domain.Conflict("delivery action is already in progress for this delivery unit")
	}
}

func reserveUnitDeliveryOutcomeReceiptTx(ctx context.Context, tx *sql.Tx, m Mutation, deliveryID string) error {
	body, err := json.Marshal(struct {
		UnitDeliveryID string `json:"unit_delivery_id"`
		State          string `json:"state"`
	}{
		UnitDeliveryID: deliveryID,
		State:          domain.RevisionDeliveryStateInProgress,
	})
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		"INSERT INTO mutation_receipts(key,method,path,payload_hash,status,body) VALUES(?,?,?,?,?,?)",
		m.Key, deliveryUnitActionMethod, m.Path, m.Hash, deliveryReceiptPendingStatus, body,
	); err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return domain.Conflict("idempotency key reused for a different request")
		}
		return err
	}
	return nil
}

func saveUnitDeliveryOutcomeReceiptTx(ctx context.Context, tx *sql.Tx, deliveryID string, delivery domain.DeliveryUnitDelivery) error {
	var key, reqPath, reqHash string
	if err := tx.QueryRowContext(ctx, "SELECT idempotency_key,request_path,request_hash FROM delivery_unit_deliveries WHERE id=?", deliveryID).Scan(&key, &reqPath, &reqHash); err != nil {
		return err
	}
	body, err := json.Marshal(delivery)
	if err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, `UPDATE mutation_receipts
 SET status=?, body=?
 WHERE key=? AND method=? AND path=? AND payload_hash=? AND status=? AND json_extract(body,'$.unit_delivery_id')=?`,
		200, body, key, deliveryUnitActionMethod, reqPath, reqHash, deliveryReceiptPendingStatus, deliveryID)
	if err != nil {
		return err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if affected != 1 {
		return domain.Conflict("delivery unit idempotency reservation missing or owned by another operation")
	}
	return nil
}

func loadInProgressUnitDeliveryIDsTx(ctx context.Context, tx *sql.Tx) ([]string, error) {
	rows, err := tx.QueryContext(ctx, "SELECT id FROM delivery_unit_deliveries WHERE state='in_progress' ORDER BY seq ASC")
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
	return ids, rows.Err()
}

func loadDeliveryUnitDeliveryByIDTx(ctx context.Context, tx *sql.Tx, deliveryID string) (domain.DeliveryUnitDelivery, error) {
	row := tx.QueryRowContext(ctx, `SELECT d.seq,d.id,d.group_id,d.unit_id,d.project_id,d.action,d.target_branch,d.delivery_branch,
 d.base_revision,d.assembled_revision,d.state,d.version,d.attempt_count,d.active_attempt_id,d.project_policy_version,
 d.external_ref,d.outcome_summary,d.unknown_reason,d.failure_reason,d.resolution,d.resolution_reason,
 d.created_at,d.updated_at,d.finished_at,d.resolved_at,u.unit_key
 FROM delivery_unit_deliveries d JOIN delivery_units u ON u.id=d.unit_id
 WHERE d.id=?`, deliveryID)
	d, err := scanDeliveryUnitDeliveryWithKey(row)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.DeliveryUnitDelivery{}, &domain.Error{Code: "not_found", Message: "delivery unit delivery not found"}
	}
	if err == nil {
		d.Recovery = domain.BuildDeliveryUnitRecoveryGuide(d)
	}
	return d, err
}

func loadDeliveryUnitDeliveryTx(ctx context.Context, tx *sql.Tx, groupID, unitID, deliveryID string) (domain.DeliveryUnitDelivery, error) {
	row := tx.QueryRowContext(ctx, `SELECT d.seq,d.id,d.group_id,d.unit_id,d.project_id,d.action,d.target_branch,d.delivery_branch,
 d.base_revision,d.assembled_revision,d.state,d.version,d.attempt_count,d.active_attempt_id,d.project_policy_version,
 d.external_ref,d.outcome_summary,d.unknown_reason,d.failure_reason,d.resolution,d.resolution_reason,
 d.created_at,d.updated_at,d.finished_at,d.resolved_at,u.unit_key
 FROM delivery_unit_deliveries d JOIN delivery_units u ON u.id=d.unit_id
 WHERE d.group_id=? AND d.unit_id=? AND d.id=?`, groupID, unitID, deliveryID)
	d, err := scanDeliveryUnitDeliveryWithKey(row)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.DeliveryUnitDelivery{}, &domain.Error{Code: "not_found", Message: "delivery unit delivery not found"}
	}
	if err == nil {
		d.Recovery = domain.BuildDeliveryUnitRecoveryGuide(d)
	}
	return d, err
}

func loadDeliveryUnitDeliveryAttemptsTx(ctx context.Context, tx *sql.Tx, deliveryID string) ([]domain.DeliveryUnitDeliveryAttempt, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id,delivery_id,attempt_number,state,external_ref,failure_reason,unknown_reason,started_at,finished_at,resolution,resolved_at
 FROM delivery_unit_delivery_attempts WHERE delivery_id=? ORDER BY attempt_number ASC`, deliveryID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []domain.DeliveryUnitDeliveryAttempt{}
	for rows.Next() {
		var a domain.DeliveryUnitDeliveryAttempt
		var finishedAt, resolvedAt sql.NullString
		if err := rows.Scan(&a.ID, &a.DeliveryID, &a.AttemptNumber, &a.State, &a.ExternalRef, &a.FailureReason, &a.UnknownReason, &a.StartedAt, &finishedAt, &a.Resolution, &resolvedAt); err != nil {
			return nil, err
		}
		if finishedAt.Valid {
			v := finishedAt.String
			a.FinishedAt = &v
		}
		if resolvedAt.Valid {
			v := resolvedAt.String
			a.ResolvedAt = &v
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func scanDeliveryUnitDelivery(r rowScanner, unitKey string) (domain.DeliveryUnitDelivery, error) {
	var d domain.DeliveryUnitDelivery
	var action string
	var finishedAt, resolvedAt sql.NullString
	err := r.Scan(
		&d.Seq, &d.ID, &d.GroupID, &d.UnitID, &d.ProjectID, &action,
		&d.TargetBranch, &d.DeliveryBranch, &d.BaseRevision, &d.AssembledRevision,
		&d.State, &d.Version, &d.AttemptCount, &d.ActiveAttemptID, &d.ProjectPolicyVersion,
		&d.ExternalRef, &d.OutcomeSummary, &d.UnknownReason, &d.FailureReason,
		&d.Resolution, &d.ResolutionReason, &d.CreatedAt, &d.UpdatedAt, &finishedAt, &resolvedAt,
	)
	if err != nil {
		return domain.DeliveryUnitDelivery{}, err
	}
	d.UnitKey = unitKey
	d.Action = domain.DeliveryAction(action)
	if finishedAt.Valid {
		v := finishedAt.String
		d.FinishedAt = &v
	}
	if resolvedAt.Valid {
		v := resolvedAt.String
		d.ResolvedAt = &v
	}
	return d, nil
}

func scanDeliveryUnitDeliveryWithKey(r rowScanner) (domain.DeliveryUnitDelivery, error) {
	var d domain.DeliveryUnitDelivery
	var action string
	var finishedAt, resolvedAt sql.NullString
	err := r.Scan(
		&d.Seq, &d.ID, &d.GroupID, &d.UnitID, &d.ProjectID, &action,
		&d.TargetBranch, &d.DeliveryBranch, &d.BaseRevision, &d.AssembledRevision,
		&d.State, &d.Version, &d.AttemptCount, &d.ActiveAttemptID, &d.ProjectPolicyVersion,
		&d.ExternalRef, &d.OutcomeSummary, &d.UnknownReason, &d.FailureReason,
		&d.Resolution, &d.ResolutionReason, &d.CreatedAt, &d.UpdatedAt, &finishedAt, &resolvedAt,
		&d.UnitKey,
	)
	if err != nil {
		return domain.DeliveryUnitDelivery{}, err
	}
	d.Action = domain.DeliveryAction(action)
	if finishedAt.Valid {
		v := finishedAt.String
		d.FinishedAt = &v
	}
	if resolvedAt.Valid {
		v := resolvedAt.String
		d.ResolvedAt = &v
	}
	return d, nil
}

func findUnitInGroupDetail(detail domain.DeliveryGroupDetail, unitID string) (domain.DeliveryUnitDetail, bool) {
	for _, u := range detail.Units {
		if u.Unit.ID == unitID {
			return u, true
		}
	}
	return domain.DeliveryUnitDetail{}, false
}

// DeliveryGroupWorkspaceContext returns the live DeliveryGroupDetail alongside
// its project's canonical root_path in one consistent read-only transaction.
func (s *Store) DeliveryGroupWorkspaceContext(ctx context.Context, groupID string) (domain.DeliveryGroupDetail, string, error) {
	if !observerUUID(groupID) {
		return domain.DeliveryGroupDetail{}, "", domain.Invalid("canonical group UUID required")
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return domain.DeliveryGroupDetail{}, "", err
	}
	defer func() { _ = tx.Rollback() }()

	detail, err := loadDeliveryGroupDetailTx(ctx, tx, groupID)
	if err != nil {
		return domain.DeliveryGroupDetail{}, "", err
	}
	var projectRoot string
	if err := tx.QueryRowContext(ctx, "SELECT root_path FROM projects WHERE id=?", detail.Group.ProjectID).Scan(&projectRoot); err != nil {
		return domain.DeliveryGroupDetail{}, "", err
	}
	return detail, projectRoot, tx.Commit()
}

// DeliveryUnitSources loads a consistent read-only snapshot of one delivery
// unit, its parent group, project root, and member source workspaces/cards
// for isolated local Git assembly and live tip verification.
func (s *Store) DeliveryUnitSources(ctx context.Context, groupID, unitID string) (DeliveryUnitSources, error) {
	if !observerUUID(groupID) || !observerUUID(unitID) {
		return DeliveryUnitSources{}, domain.Invalid("canonical group and unit UUIDs required")
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return DeliveryUnitSources{}, err
	}
	defer func() { _ = tx.Rollback() }()

	detail, err := loadDeliveryGroupDetailTx(ctx, tx, groupID)
	if err != nil {
		return DeliveryUnitSources{}, err
	}
	unitDetail, ok := findUnitInGroupDetail(detail, unitID)
	if !ok {
		return DeliveryUnitSources{}, &domain.Error{Code: "not_found", Message: "delivery unit not found"}
	}
	var projectRoot string
	if err := tx.QueryRowContext(ctx, "SELECT root_path FROM projects WHERE id=?", detail.Group.ProjectID).Scan(&projectRoot); err != nil {
		return DeliveryUnitSources{}, err
	}
	members := make([]DeliveryUnitMemberSource, 0, len(unitDetail.Members))
	for _, m := range unitDetail.Members {
		req, err := requestRecord[domain.Request](tx.QueryRowContext(ctx, "SELECT record FROM work_requests WHERE id=?", m.RequestID))
		if err != nil {
			return DeliveryUnitSources{}, err
		}
		ws, hasWS, err := loadRequestWorkspace(ctx, tx, m.RequestID)
		if err != nil {
			return DeliveryUnitSources{}, err
		}
		src := DeliveryUnitMemberSource{
			RequestID:    m.RequestID,
			Workspace:    ws,
			HasWorkspace: hasWS,
		}
		if req.Result != nil {
			src.VerifiedRevision = req.Result.Revision
			src.Cards = append([]domain.VerifiedCard{}, req.Result.Cards...)
		}
		members = append(members, src)
	}
	return DeliveryUnitSources{
		GroupDetail: detail,
		UnitDetail:  unitDetail,
		ProjectRoot: projectRoot,
		Members:     members,
	}, tx.Commit()
}
