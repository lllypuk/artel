package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

// ClaimedMergeTrainCandidate is the head item atomically claimed for assembly
// and verification on a single (repo_queue_key, target_branch) queue.
type ClaimedMergeTrainCandidate struct {
	Item                 domain.MergeTrainItem
	AttemptID            string
	AttemptNumber        int
	CandidateGen         int64
	IsFinalPlanCandidate bool
	HasPriorReview       bool
}

// ErrMergeTrainPublishDeferred signals that a resumed publish_branch/upsert_mr
// from awaiting_manual_merge cannot proceed yet because another item holds the
// sequential queue slot or a delivery-group sibling is blocked.
var ErrMergeTrainPublishDeferred = errors.New("merge train publish deferred by queue or blocked sibling")

// MergeTrainClaimSkip filters out temporarily backed-off items, failing clone
// roots, or delivery groups with deferred MR inspections when claiming the next
// ready queued candidate. DeferredGroupCauses maps each deferred group ID to
// the item IDs that caused its deferral so an active item only releases its
// queue slot when a different sibling caused the deferral.
type MergeTrainClaimSkip struct {
	ItemIDs             []string
	BackedOffItemIDs    []string
	ProjectRoots        []string
	DeliveryGroupIDs    []string
	DeferredGroupCauses map[string][]string
}

// RecordMergeTrainVerificationInput persists trusted local check, revmux, and
// optional cross-task plan check outcomes for an exact candidate generation.
type RecordMergeTrainVerificationInput struct {
	CandidateGen     int64
	AttemptID        string
	ChecksPassed     bool
	ChecksSummary    string
	ChecksMS         int64
	ReviewRan        bool
	ReviewPassed     bool
	ReviewRef        string
	ReviewMS         int64
	EpicCheckRan     bool
	EpicCheckPassed  bool
	EpicCheckSummary string
	EpicReviewRan    bool
	EpicReviewPassed bool
	EpicReviewRef    string
	BlockReason      string
	HasTarget        bool
}

// BeginMergeTrainIntentInput reserves a write-ahead external intent before
// calling MergeTrainTarget (with SQLite transaction committed prior to I/O).
type BeginMergeTrainIntentInput struct {
	ItemID               string
	Action               domain.MergeTrainIntentAction
	IntentKey            string
	CandidateGen         int64
	ExpectedVersion      int64
	ExpectedBaseRevision string
	ExpectedHeadRevision string
	ExpectedApprovalVer  int64
	MRID                 string
	MRIID                string
	MRURL                string
	DeferredGroupCauses  map[string][]string
	BackedOffItemIDs     []string
}

// FinishMergeTrainIntentInput records the observed outcome of a write-ahead
// external intent after target I/O completes or fails.
type FinishMergeTrainIntentInput struct {
	State          string
	MRID           string
	MRIID          string
	MRURL          string
	ExternalRef    string
	MergedRevision string
	OutcomeSummary string
	UnknownReason  string
	FailureReason  string
	NextItemState  domain.MergeTrainItemState
	WaitReason     string
	BlockReason    string
	StaleReason    string
}

// RecordMergeTrainObservationInput persists a read-only MR/CI inspection result
// for an exact (base_revision, head_revision) pair.
type RecordMergeTrainObservationInput struct {
	ExpectedVersion         int64
	ExpectedRequestID       string
	ExpectedApprovalVersion int64
	CandidateGen            int64
	BaseRevision            string
	HeadRevision            string
	MRState                 domain.MergeTrainMRState
	CIStatus                domain.MergeTrainCIStatus
	CISummary               string
	MergedRevision          string
	NextState               domain.MergeTrainItemState
	WaitReason              string
	BlockReason             string
	StaleReason             string
}

// ResolveMergeTrainIntentInput resolves an unknown write-ahead intent after
// read-only reconciliation or explicit owner confirmation.
type ResolveMergeTrainIntentInput struct {
	Actor                          string `json:"-"`
	ExpectedVersion                int64  `json:"expected_version"`
	Resolution                     string `json:"resolution"`
	Reason                         string `json:"reason"`
	MRID                           string `json:"mr_id,omitempty"`
	MRIID                          string `json:"mr_iid,omitempty"`
	MRURL                          string `json:"mr_url,omitempty"`
	ExternalRef                    string `json:"external_ref,omitempty"`
	MergedRevision                 string `json:"merged_revision,omitempty"`
	RuntimeExternalDeliveryEnabled bool   `json:"-"`
	PublicReconcileReceipt         bool   `json:"-"`
}

// MergeTrainRefIntent records durable local staging branch ref intent.
type MergeTrainRefIntent struct {
	ItemID           string
	DeliveryBranch   string
	Operation        string
	PreviousRevision string
	TargetRevision   string
	UpdatedAt        string
}

type mergeTrainClaimCand struct {
	id, projectID, projectRoot, repoCommonDir, depsJSON, reqID, waitStarted, deliveryGroupID string
}

func hasOtherDeferredGroupCause(causes map[string][]string, groupID, itemID string) bool {
	if groupID == "" || len(causes) == 0 {
		return false
	}
	for _, causeID := range causes[groupID] {
		if causeID != itemID {
			return true
		}
	}
	return false
}

func isQueueFrozenByMergeIntentTx(ctx context.Context, tx *sql.Tx, repoQueueKey, targetBranch string) (bool, error) {
	var frozenCount int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM merge_train_intents i
		JOIN merge_train_items m ON m.id=i.item_id
		WHERE m.repo_queue_key=? AND m.target_branch=? AND i.action='merge_mr' AND i.state IN ('in_progress','unknown')`,
		repoQueueKey, targetBranch,
	).Scan(&frozenCount); err != nil {
		return false, err
	}
	return frozenCount > 0, nil
}

func isBackedOffUnpublishedWaiter(state, waitReason, mrID string, hasPublishedBranch bool, itemID string, backedOffIDs []string) bool {
	return state == string(domain.MergeTrainStateAwaitingManualMerge) &&
		waitReason == domain.MergeTrainReasonPublishPermissionMissing &&
		mrID == "" && !hasPublishedBranch &&
		slices.Contains(backedOffIDs, itemID)
}

func queueReadyForClaimTx(ctx context.Context, tx *sql.Tx, repoQueueKey, targetBranch string, skip MergeTrainClaimSkip) (bool, error) {
	rows, err := tx.QueryContext(ctx, `SELECT m.id, m.state, m.wait_reason, m.mr_id, coalesce(m.delivery_group_id,''),
		CASE WHEN EXISTS (
			SELECT 1 FROM merge_train_intents i
			WHERE i.item_id=m.id AND i.action='publish_branch' AND i.state='succeeded'
		) THEN 1 ELSE 0 END
		FROM merge_train_items m
		JOIN projects p ON p.id=m.project_id
		WHERE m.repo_queue_key=? AND m.target_branch=? AND p.archived=0
		  AND (m.state IN ('assembling','verifying','publishing','merging','mr_open_ci_pending')
		       OR (m.state='awaiting_manual_merge' AND m.wait_reason!=?))`,
		repoQueueKey, targetBranch, domain.MergeTrainReasonExternalDeliveryDisabled,
	)
	if err != nil {
		return false, err
	}
	type activeItem struct {
		id, state, waitReason, mrID, groupID string
		hasPublishedBranch                   bool
	}
	var actives []activeItem
	for rows.Next() {
		var a activeItem
		var pubInt int
		if err := rows.Scan(&a.id, &a.state, &a.waitReason, &a.mrID, &a.groupID, &pubInt); err != nil {
			_ = rows.Close()
			return false, err
		}
		a.hasPublishedBranch = pubInt != 0
		actives = append(actives, a)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return false, err
	}
	_ = rows.Close()
	for _, a := range actives {
		if domain.MergeTrainItemState(a.state).IsActiveExecution() {
			return false, nil
		}
		if isBackedOffUnpublishedWaiter(a.state, a.waitReason, a.mrID, a.hasPublishedBranch, a.id, skip.BackedOffItemIDs) {
			continue
		}
		if hasOtherDeferredGroupCause(skip.DeferredGroupCauses, a.groupID, a.id) {
			continue
		}
		if blockedSibling, err := hasBlockedGroupSiblingTx(ctx, tx, a.groupID, a.id); err != nil {
			return false, err
		} else if blockedSibling {
			continue
		}
		return false, nil
	}
	frozen, err := isQueueFrozenByMergeIntentTx(ctx, tx, repoQueueKey, targetBranch)
	if err != nil {
		return false, err
	}
	return !frozen, nil
}

func pickNextQueuedCandidateTx(ctx context.Context, tx *sql.Tx, s *Store, repoQueueKey, targetBranch string, claimOpts *ProjectWorkClaimOptions, skip MergeTrainClaimSkip) (*mergeTrainClaimCand, domain.Request, error) {
	rows, err := tx.QueryContext(ctx, `SELECT m.id, m.project_id, coalesce(m.source_project_root,''), coalesce(m.source_repo_common_dir,''), m.depends_on_json, m.current_request_id, coalesce(m.queue_wait_started_at,''), coalesce(m.delivery_group_id,'')
		FROM merge_train_items m
		JOIN projects p ON p.id=m.project_id
		WHERE m.repo_queue_key=? AND m.target_branch=? AND p.archived=0 AND m.state='queued'
		  AND (m.source_project_root='' OR m.source_project_root=p.root_path)
		ORDER BY m.enqueued_at ASC, m.seq ASC`,
		repoQueueKey, targetBranch,
	)
	if err != nil {
		return nil, domain.Request{}, err
	}
	var cands []mergeTrainClaimCand
	for rows.Next() {
		var c mergeTrainClaimCand
		if err := rows.Scan(&c.id, &c.projectID, &c.projectRoot, &c.repoCommonDir, &c.depsJSON, &c.reqID, &c.waitStarted, &c.deliveryGroupID); err != nil {
			_ = rows.Close()
			return nil, domain.Request{}, err
		}
		cands = append(cands, c)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, domain.Request{}, err
	}
	_ = rows.Close()
	for i := range cands {
		if slices.Contains(skip.ItemIDs, cands[i].id) ||
			(cands[i].projectRoot != "" && slices.Contains(skip.ProjectRoots, cands[i].projectRoot)) ||
			(cands[i].deliveryGroupID != "" && slices.Contains(skip.DeliveryGroupIDs, cands[i].deliveryGroupID)) {
			continue
		}
		req, ok, err := candidateEligibleForClaimTx(ctx, tx, s, cands[i], claimOpts)
		if err != nil {
			return nil, domain.Request{}, err
		}
		if ok {
			return &cands[i], req, nil
		}
	}
	return nil, domain.Request{}, nil
}

func hasBlockedGroupSiblingTx(ctx context.Context, tx *sql.Tx, deliveryGroupID, itemID string) (bool, error) {
	if deliveryGroupID == "" {
		return false, nil
	}
	var cnt int
	if err := tx.QueryRowContext(ctx,
		`SELECT count(*) FROM merge_train_items
		 WHERE delivery_group_id=? AND id!=?
		   AND (state='reconcile_required' OR (state NOT IN ('merged','cancelled') AND mr_state='merged'))`,
		deliveryGroupID, itemID,
	).Scan(&cnt); err != nil {
		return false, err
	}
	return cnt > 0, nil
}

func candidateEligibleForClaimTx(ctx context.Context, tx *sql.Tx, s *Store, c mergeTrainClaimCand, claimOpts *ProjectWorkClaimOptions) (domain.Request, bool, error) {
	if c.deliveryGroupID != "" {
		allowed, err := isMergeTrainGroupAllowedNowTx(ctx, tx, c.deliveryGroupID)
		if err != nil || !allowed {
			return domain.Request{}, false, err
		}
		blockedSibling, err := hasBlockedGroupSiblingTx(ctx, tx, c.deliveryGroupID, c.id)
		if err != nil || blockedSibling {
			return domain.Request{}, false, err
		}
	}
	if claimOpts != nil {
		hasCap, err := hasMergeTrainExecutionCapacityTx(ctx, tx, s, c.projectID, c.projectRoot, c.repoCommonDir, *claimOpts)
		if err != nil || !hasCap {
			return domain.Request{}, false, err
		}
	}
	var deps []string
	if err := json.Unmarshal([]byte(c.depsJSON), &deps); err != nil {
		return domain.Request{}, false, err
	}
	okDeps, err := areMergeTrainDepsMergedTx(ctx, tx, deps)
	if err != nil || !okDeps {
		return domain.Request{}, false, err
	}
	req, err := loadWorkRequestTx(ctx, tx, c.reqID)
	if err != nil {
		return domain.Request{}, false, err
	}
	if req.State != "done" || req.Result == nil || !validRevision(req.Result.Revision) {
		return domain.Request{}, false, nil
	}
	var openInt int
	if err := tx.QueryRowContext(ctx,
		"SELECT count(*) FROM merge_train_intents WHERE item_id=? AND state IN ('in_progress','unknown')",
		c.id,
	).Scan(&openInt); err != nil {
		return domain.Request{}, false, err
	}
	return req, openInt == 0, nil
}

// ClaimMergeTrainCandidate atomically selects and claims the first eligible
// queued item on (repoQueueKey, targetBranch), respecting FIFO order,
// confirmed-merged dependencies, and unknown-merge queue freezes.
func (s *Store) ClaimMergeTrainCandidate(ctx context.Context, repoQueueKey, targetBranch string) (*ClaimedMergeTrainCandidate, error) {
	return s.ClaimMergeTrainCandidateWithOptions(ctx, repoQueueKey, targetBranch, nil, MergeTrainClaimSkip{})
}

// ClaimMergeTrainCandidateWithOptions claims the next eligible merge train
// candidate while enforcing shared project and repository concurrency limits
// from claimOpts when supplied and skipping backed-off items or clone roots.
func (s *Store) ClaimMergeTrainCandidateWithOptions(ctx context.Context, repoQueueKey, targetBranch string, claimOpts *ProjectWorkClaimOptions, skip MergeTrainClaimSkip) (*ClaimedMergeTrainCandidate, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	now := s.acpNow()
	nowStr := now.Format(time.RFC3339Nano)
	if err := refreshQueueItemStatesTx(ctx, tx, repoQueueKey, targetBranch, nowStr); err != nil {
		return nil, err
	}
	ready, err := queueReadyForClaimTx(ctx, tx, repoQueueKey, targetBranch, skip)
	if err != nil || !ready {
		if err != nil {
			return nil, err
		}
		return nil, tx.Commit()
	}
	picked, pickedReq, err := pickNextQueuedCandidateTx(ctx, tx, s, repoQueueKey, targetBranch, claimOpts, skip)
	if err != nil || picked == nil {
		if err != nil {
			return nil, err
		}
		return nil, tx.Commit()
	}
	claimed, err := persistClaimedMergeTrainCandidateTx(ctx, tx, *picked, pickedReq, now, nowStr)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return claimed, nil
}

func persistClaimedMergeTrainCandidateTx(ctx context.Context, tx *sql.Tx, picked mergeTrainClaimCand, pickedReq domain.Request, now time.Time, nowStr string) (*ClaimedMergeTrainCandidate, error) {
	raw, err := loadRawMergeTrainItemTx(ctx, tx, picked.id)
	if err != nil {
		return nil, err
	}
	addWaitMS := elapsedMSSince(picked.waitStarted, now)
	isFinalPlan, err := isFinalPlanCandidateTx(ctx, tx, raw)
	if err != nil {
		return nil, err
	}
	nextRevReq, err := effectiveMergeTrainReviewRequiredTx(ctx, tx, raw.ID, pickedReq, raw.ReviewRequired)
	if err != nil {
		return nil, err
	}
	nextGen := raw.CandidateGen + 1
	var maxAttempt int
	if err := tx.QueryRowContext(ctx,
		"SELECT coalesce(max(attempt_number),0) FROM merge_train_attempts WHERE item_id=?",
		raw.ID,
	).Scan(&maxAttempt); err != nil {
		return nil, err
	}
	var priorReviews int
	if err := tx.QueryRowContext(ctx,
		"SELECT count(*) FROM merge_train_attempts WHERE item_id=? AND (review_ref != '' OR review_passed = 1)",
		raw.ID,
	).Scan(&priorReviews); err != nil {
		return nil, err
	}
	nextAttempt := maxAttempt + 1
	attemptID := uuid.NewV4().String()

	if _, err := tx.ExecContext(ctx, `UPDATE merge_train_items
		SET state='assembling', wait_reason='', block_reason='',
		    candidate_gen=?, source_request_revision=?, review_required=?, epic_check_required=?,
		    checks_passed=0, checks_summary='', review_passed=0, review_ref='',
		    epic_check_passed=0, epic_check_summary='', epic_review_passed=0, epic_review_ref='',
		    queue_wait_ms=queue_wait_ms+?, queue_wait_started_at=NULL,
		    version=version+1, updated_at=?
		WHERE id=? AND version=?`,
		nextGen, pickedReq.Result.Revision, boolToInt(nextRevReq), boolToInt(isFinalPlan), addWaitMS, nowStr, raw.ID, raw.Version,
	); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO merge_train_attempts(
		id,item_id,attempt_number,candidate_gen,request_id,approval_version,
		base_revision,source_request_revision,assembled_revision,outcome,started_at
	) VALUES(?,?,?,?,?,?,'',?,'','running',?)`,
		attemptID, raw.ID, nextAttempt, nextGen, raw.CurrentRequestID, raw.ApprovalVersion,
		pickedReq.Result.Revision, nowStr,
	); err != nil {
		return nil, err
	}
	updated, err := loadEnrichedMergeTrainItemTx(ctx, tx, raw.ID, false, now)
	if err != nil {
		return nil, err
	}
	return &ClaimedMergeTrainCandidate{
		Item:                 updated,
		AttemptID:            attemptID,
		AttemptNumber:        nextAttempt,
		CandidateGen:         nextGen,
		IsFinalPlanCandidate: isFinalPlan,
		HasPriorReview:       priorReviews > 0,
	}, nil
}

// ReserveMergeTrainReviewRound durably records a revmux dispatch against the
// item's configured round budget before launching the subprocess, so repeated
// base drift cannot bypass max_rounds even when verification is invalidated
// before RecordMergeTrainVerification runs.
func (s *Store) ReserveMergeTrainReviewRound(ctx context.Context, itemID, attemptID string, focusInteraction bool, maxRounds int) (bool, error) {
	if !observerUUID(itemID) || !observerUUID(attemptID) || maxRounds < 1 {
		return false, domain.Invalid("canonical item_id, attempt_id, and positive max_rounds required")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()

	col := "review_dispatched"
	countSQL := `SELECT count(*) FROM merge_train_attempts
		WHERE item_id=? AND (review_dispatched = 1 OR review_ref != '' OR review_passed = 1)`
	if focusInteraction {
		col = "epic_review_dispatched"
		countSQL = `SELECT count(*) FROM merge_train_attempts
			WHERE item_id=? AND (epic_review_dispatched = 1 OR epic_review_ref != '' OR epic_review_passed = 1)`
	}
	var used int
	if err := tx.QueryRowContext(ctx, countSQL, itemID).Scan(&used); err != nil {
		return false, err
	}
	if used >= maxRounds {
		return false, tx.Commit()
	}
	// #nosec G201 -- col is strictly one of two compile-time column constants.
	res, err := tx.ExecContext(ctx,
		"UPDATE merge_train_attempts SET "+col+"=1 WHERE id=? AND item_id=?",
		attemptID, itemID,
	)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	if n != 1 {
		return false, domain.Conflict("merge train attempt not found for review round reservation")
	}
	return true, tx.Commit()
}

func elapsedMSSince(tsStr string, now time.Time) int64 {
	if tsStr == "" {
		return 0
	}
	ts, err := time.Parse(time.RFC3339Nano, tsStr)
	if err != nil || !now.After(ts) {
		return 0
	}
	return now.Sub(ts).Milliseconds()
}

func isFinalPlanCandidateTx(ctx context.Context, tx *sql.Tx, item domain.MergeTrainItem) (bool, error) {
	if item.DeliveryGroupID == "" {
		return item.PlanFinalCheckProfile != "", nil
	}
	// Scope to the latest generation per delivery_unit_id so re-enqueueing a
	// cancelled group does not treat superseded cancelled rows as unmerged
	// siblings, while a still-cancelled unreplaced unit keeps the plan open.
	rows, err := tx.QueryContext(ctx, `SELECT id, coalesce(delivery_unit_id,''), state
		FROM merge_train_items
		WHERE delivery_group_id=?
		ORDER BY seq ASC`,
		item.DeliveryGroupID,
	)
	if err != nil {
		return false, err
	}
	defer func() { _ = rows.Close() }()
	type unitRow struct {
		id    string
		state string
	}
	latestByUnit := make(map[string]unitRow)
	for rows.Next() {
		var id, unitID, st string
		if err := rows.Scan(&id, &unitID, &st); err != nil {
			return false, err
		}
		if unitID == "" {
			if st == string(domain.MergeTrainStateCancelled) {
				continue
			}
			unitID = "item:" + id
		}
		latestByUnit[unitID] = unitRow{id: id, state: st}
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	for _, u := range latestByUnit {
		if u.id == item.ID {
			continue
		}
		if u.state != string(domain.MergeTrainStateMerged) {
			return false, nil
		}
	}
	return true, nil
}

func refreshQueueItemStatesTx(ctx context.Context, tx *sql.Tx, repoQueueKey, targetBranch, nowStr string) error {
	rows, err := tx.QueryContext(ctx, `SELECT m.id, m.current_request_id, m.depends_on_json, m.state
		FROM merge_train_items m
		JOIN projects p ON p.id=m.project_id
		WHERE p.archived=0 AND m.repo_queue_key=? AND m.target_branch=? AND m.state IN ('waiting_request','waiting_dependency')`,
		repoQueueKey, targetBranch,
	)
	if err != nil {
		return err
	}
	type waitRow struct {
		id, reqID, depsJSON, state string
	}
	var list []waitRow
	for rows.Next() {
		var w waitRow
		if err := rows.Scan(&w.id, &w.reqID, &w.depsJSON, &w.state); err != nil {
			_ = rows.Close()
			return err
		}
		list = append(list, w)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	_ = rows.Close()
	for _, w := range list {
		var deps []string
		if err := json.Unmarshal([]byte(w.depsJSON), &deps); err != nil {
			return err
		}
		depsOK, err := areMergeTrainDepsMergedTx(ctx, tx, deps)
		if err != nil {
			return err
		}
		req, err := loadWorkRequestTx(ctx, tx, w.reqID)
		if err != nil {
			return err
		}
		nextState, nextWait, waitStarted := initialMergeTrainItemState(req, depsOK, nowStr)
		if string(nextState) == w.state {
			continue
		}
		sourceRev := ""
		if req.State == "done" && req.Result != nil {
			sourceRev = req.Result.Revision
		}
		if _, err := tx.ExecContext(ctx, `UPDATE merge_train_items
			SET state=?, wait_reason=?, source_request_revision=CASE WHEN ?!='' THEN ? ELSE source_request_revision END,
			    queue_wait_started_at=?, version=version+1, updated_at=?
			WHERE id=?`,
			string(nextState), nextWait, sourceRev, sourceRev, nullable(waitStarted), nowStr, w.id,
		); err != nil {
			return err
		}
	}
	return nil
}

// RecordMergeTrainAssembled transitions an active assembling candidate to
// verifying with exact (base_revision, source_request_revision, assembled_revision).
func (s *Store) RecordMergeTrainAssembled(ctx context.Context, itemID, attemptID string, candidateGen int64, baseRev, sourceRev, assembledRev string) (domain.MergeTrainItem, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.MergeTrainItem{}, err
	}
	defer func() { _ = tx.Rollback() }()
	now := s.acpNow()
	nowStr := now.Format(time.RFC3339Nano)
	res, err := tx.ExecContext(ctx, `UPDATE merge_train_items
		SET state='verifying', base_revision=?, source_request_revision=?, assembled_revision=?,
		    stale_reason=CASE WHEN stale_reason=? THEN stale_reason ELSE '' END,
		    version=version+1, updated_at=?
		WHERE id=? AND state='assembling' AND candidate_gen=?`,
		baseRev, sourceRev, assembledRev, domain.MergeTrainReasonMRReopened, nowStr, itemID, candidateGen,
	)
	if err != nil {
		return domain.MergeTrainItem{}, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return domain.MergeTrainItem{}, err
	}
	if n != 1 {
		return domain.MergeTrainItem{}, domain.Conflict("merge train candidate generation changed during assembly")
	}
	if _, err := tx.ExecContext(ctx, `UPDATE merge_train_attempts
		SET base_revision=?, source_request_revision=?, assembled_revision=?
		WHERE id=? AND item_id=?`,
		baseRev, sourceRev, assembledRev, attemptID, itemID,
	); err != nil {
		return domain.MergeTrainItem{}, err
	}
	it, err := loadEnrichedMergeTrainItemTx(ctx, tx, itemID, false, now)
	if err != nil {
		return domain.MergeTrainItem{}, err
	}
	return it, tx.Commit()
}

// RecordMergeTrainConflict moves an assembling candidate to needs_rework and
// releases the queue head so independent items can proceed. If a previous
// candidate delivery branch existed, records a durable delete ref intent in
// the same transaction so a crash before Git branch removal reconciles cleanly.
func (s *Store) RecordMergeTrainConflict(ctx context.Context, itemID, attemptID string, candidateGen int64, baseRev, summary string) (domain.MergeTrainItem, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.MergeTrainItem{}, err
	}
	defer func() { _ = tx.Rollback() }()
	raw, err := loadRawMergeTrainItemTx(ctx, tx, itemID)
	if err != nil {
		return domain.MergeTrainItem{}, err
	}
	now := s.acpNow()
	nowStr := now.Format(time.RFC3339Nano)
	res, err := tx.ExecContext(ctx, `UPDATE merge_train_items
		SET state='needs_rework', wait_reason='', block_reason=?, base_revision=?, assembled_revision='',
		    checks_summary=?, version=version+1, updated_at=?
		WHERE id=? AND state='assembling' AND candidate_gen=?`,
		domain.MergeTrainReasonConflict, baseRev, summary, nowStr, itemID, candidateGen,
	)
	if err != nil {
		return domain.MergeTrainItem{}, err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return domain.MergeTrainItem{}, domain.Conflict("merge train candidate generation changed during conflict recording")
	}
	if raw.AssembledRevision != "" && raw.DeliveryBranch != "" {
		if _, err := tx.ExecContext(ctx, `INSERT INTO merge_train_ref_intents(
			item_id, delivery_branch, operation, previous_revision, target_revision, updated_at
		) VALUES(?,?,'delete',?,'',?)
		ON CONFLICT(item_id) DO UPDATE SET
			delivery_branch=excluded.delivery_branch,
			operation=excluded.operation,
			previous_revision=excluded.previous_revision,
			target_revision=excluded.target_revision,
			updated_at=excluded.updated_at`,
			itemID, raw.DeliveryBranch, raw.AssembledRevision, nowStr,
		); err != nil {
			return domain.MergeTrainItem{}, err
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE merge_train_attempts
		SET base_revision=?, outcome='conflict', checks_summary=?, finished_at=?
		WHERE id=? AND item_id=?`,
		baseRev, summary, nowStr, attemptID, itemID,
	); err != nil {
		return domain.MergeTrainItem{}, err
	}
	it, err := loadEnrichedMergeTrainItemTx(ctx, tx, itemID, false, now)
	if err != nil {
		return domain.MergeTrainItem{}, err
	}
	return it, tx.Commit()
}

func resolveVerificationTransition(raw domain.MergeTrainItem, in RecordMergeTrainVerificationInput) (domain.MergeTrainItemState, string, string, domain.MergeTrainAttemptOutcome) {
	epicSatisfied := !raw.EpicCheckRequired || ((raw.PlanFinalCheckProfile != "" || raw.ReviewRequired) &&
		(raw.PlanFinalCheckProfile == "" || (in.EpicCheckRan && in.EpicCheckPassed)) &&
		(!raw.ReviewRequired || (in.EpicReviewRan && in.EpicReviewPassed)))
	allPassed := in.ChecksPassed &&
		(!raw.ReviewRequired || in.ReviewPassed) &&
		epicSatisfied
	if allPassed {
		if !in.HasTarget {
			return domain.MergeTrainStateAwaitingManualMerge, domain.MergeTrainReasonExternalDeliveryDisabled, "", domain.MergeTrainAttemptPassed
		}
		return domain.MergeTrainStatePublishing, "", "", domain.MergeTrainAttemptPassed
	}
	block := in.BlockReason
	if block == "" {
		block = defaultVerificationBlockReason(raw, in)
	}
	return domain.MergeTrainStateNeedsRework, "", block, domain.MergeTrainAttemptFailed
}

func defaultVerificationBlockReason(raw domain.MergeTrainItem, in RecordMergeTrainVerificationInput) string {
	switch {
	case !in.ChecksPassed:
		return domain.MergeTrainReasonCheckFailed
	case raw.ReviewRequired && !in.ReviewPassed:
		return domain.MergeTrainReasonReviewFailed
	case raw.EpicCheckRequired && raw.PlanFinalCheckProfile == "" && !raw.ReviewRequired:
		return domain.MergeTrainReasonEpicCheckFailed
	case raw.EpicCheckRequired && raw.PlanFinalCheckProfile != "" && (!in.EpicCheckRan || !in.EpicCheckPassed):
		return domain.MergeTrainReasonEpicCheckFailed
	case raw.EpicCheckRequired && raw.ReviewRequired && (!in.EpicReviewRan || !in.EpicReviewPassed):
		return domain.MergeTrainReasonEpicReviewFailed
	default:
		return domain.MergeTrainReasonCheckFailed
	}
}

// RecordMergeTrainVerification records trusted local checks, revmux, and
// optional cross-task plan check verdicts for the exact assembled candidate.
func (s *Store) RecordMergeTrainVerification(ctx context.Context, itemID string, in RecordMergeTrainVerificationInput) (domain.MergeTrainItem, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.MergeTrainItem{}, err
	}
	defer func() { _ = tx.Rollback() }()
	raw, err := loadRawMergeTrainItemTx(ctx, tx, itemID)
	if err != nil {
		return domain.MergeTrainItem{}, err
	}
	if raw.State != domain.MergeTrainStateVerifying || raw.CandidateGen != in.CandidateGen {
		return domain.MergeTrainItem{}, domain.Conflict("merge train candidate is no longer verifying this generation")
	}
	req, err := loadWorkRequestTx(ctx, tx, raw.CurrentRequestID)
	if err != nil {
		return domain.MergeTrainItem{}, err
	}
	reviewRequiredNow, err := effectiveMergeTrainReviewRequiredTx(ctx, tx, raw.ID, req, raw.ReviewRequired)
	if err != nil {
		return domain.MergeTrainItem{}, err
	}
	now := s.acpNow()
	nowStr := now.Format(time.RFC3339Nano)
	// If the project switched to mandatory revmux while local checks were
	// running (so review was not run on this candidate), requeue cleanly with
	// review_required=1 instead of recording a passed unreviewed verdict.
	if reviewRequiredNow && !raw.ReviewRequired && in.ChecksPassed {
		if _, err := tx.ExecContext(ctx, `UPDATE merge_train_items
			SET state='queued', wait_reason='', block_reason='',
			    stale_reason=CASE WHEN stale_reason=? THEN stale_reason ELSE ? END,
			    review_required=1, checks_passed=0, checks_summary='', review_passed=0, review_ref='',
			    epic_check_passed=0, epic_check_summary='', epic_review_passed=0, epic_review_ref='',
			    local_checks_ms=local_checks_ms+?, review_ms=review_ms+?,
			    queue_wait_started_at=?, version=version+1, updated_at=?
			WHERE id=? AND version=?`,
			domain.MergeTrainReasonMRReopened, domain.MergeTrainReasonCriteriaChanged,
			max(0, in.ChecksMS), max(0, in.ReviewMS), nowStr, nowStr, itemID, raw.Version,
		); err != nil {
			return domain.MergeTrainItem{}, err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE merge_train_attempts
			SET outcome='stale', invalidated_reason=?, local_checks_ms=?, review_ms=?, finished_at=?
			WHERE id=? AND item_id=?`,
			domain.MergeTrainReasonCriteriaChanged, max(0, in.ChecksMS), max(0, in.ReviewMS), nowStr, in.AttemptID, itemID,
		); err != nil {
			return domain.MergeTrainItem{}, err
		}
		it, err := loadEnrichedMergeTrainItemTx(ctx, tx, itemID, in.HasTarget, now)
		if err != nil {
			return domain.MergeTrainItem{}, err
		}
		return it, tx.Commit()
	}
	raw.ReviewRequired = reviewRequiredNow
	nextState, nextWait, nextBlock, attemptOutcome := resolveVerificationTransition(raw, in)

	cp, rp, ecr, ecp, erp := boolToInt(in.ChecksPassed), boolToInt(in.ReviewPassed), boolToInt(in.EpicCheckRan), boolToInt(in.EpicCheckPassed), boolToInt(in.EpicReviewPassed)
	if _, err := tx.ExecContext(ctx, `UPDATE merge_train_items
		SET state=?, wait_reason=?, block_reason=?, review_required=?,
		    checks_passed=?, checks_summary=?, review_passed=?, review_ref=?,
		    epic_check_passed=?, epic_check_summary=?, epic_review_passed=?, epic_review_ref=?,
		    local_checks_ms=local_checks_ms+?, review_ms=review_ms+?,
		    version=version+1, updated_at=?
		WHERE id=? AND version=?`,
		string(nextState), nextWait, nextBlock, boolToInt(reviewRequiredNow),
		cp, in.ChecksSummary, rp, in.ReviewRef,
		ecp, in.EpicCheckSummary, erp, in.EpicReviewRef,
		max(0, in.ChecksMS), max(0, in.ReviewMS), nowStr,
		itemID, raw.Version,
	); err != nil {
		return domain.MergeTrainItem{}, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE merge_train_attempts
		SET outcome=?, checks_passed=?, checks_summary=?, review_passed=?, review_ref=?,
		    epic_check_ran=?, epic_check_passed=?, epic_check_summary=?, epic_review_passed=?, epic_review_ref=?,
		    local_checks_ms=?, review_ms=?, finished_at=?
		WHERE id=? AND item_id=?`,
		string(attemptOutcome), cp, in.ChecksSummary, rp, in.ReviewRef,
		ecr, ecp, in.EpicCheckSummary, erp, in.EpicReviewRef,
		max(0, in.ChecksMS), max(0, in.ReviewMS), nowStr, in.AttemptID, itemID,
	); err != nil {
		return domain.MergeTrainItem{}, err
	}
	it, err := loadEnrichedMergeTrainItemTx(ctx, tx, itemID, in.HasTarget, now)
	if err != nil {
		return domain.MergeTrainItem{}, err
	}
	return it, tx.Commit()
}

func ensureMergeTrainProjectRootMatchesTx(ctx context.Context, tx *sql.Tx, itemID, projectID string) error {
	var srcRoot, curRoot string
	if err := tx.QueryRowContext(ctx,
		`SELECT coalesce(m.source_project_root,''), coalesce(p.root_path,'')
		 FROM merge_train_items m
		 JOIN projects p ON p.id=m.project_id
		 WHERE m.id=? AND p.id=?`,
		itemID, projectID,
	).Scan(&srcRoot, &curRoot); err != nil {
		return err
	}
	if srcRoot != "" && srcRoot != curRoot {
		return domain.Conflict("project root changed since merge train item was pinned")
	}
	return nil
}

// InvalidateMergeTrainCandidate marks prior verdicts stale (e.g. after base
// branch drift) and returns the item to queued for fresh assembly and checks.
func (s *Store) InvalidateMergeTrainCandidate(ctx context.Context, itemID string, candidateGen int64, staleReason string) (domain.MergeTrainItem, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.MergeTrainItem{}, err
	}
	defer func() { _ = tx.Rollback() }()
	raw, err := loadRawMergeTrainItemTx(ctx, tx, itemID)
	if err != nil {
		return domain.MergeTrainItem{}, err
	}
	if !raw.State.IsActiveExecution() {
		if err := writableProjectTx(ctx, tx, raw.ProjectID); err != nil {
			return domain.MergeTrainItem{}, err
		}
	}
	if err := ensureMergeTrainProjectRootMatchesTx(ctx, tx, itemID, raw.ProjectID); err != nil {
		return domain.MergeTrainItem{}, err
	}
	if raw.State.IsTerminal() || raw.State == domain.MergeTrainStateReconcileRequired {
		return domain.MergeTrainItem{}, domain.Conflict("cannot invalidate item in state " + string(raw.State))
	}
	if candidateGen > 0 && raw.CandidateGen != candidateGen {
		return domain.MergeTrainItem{}, domain.Conflict("merge train candidate generation changed")
	}
	now := s.acpNow()
	nowStr := now.Format(time.RFC3339Nano)
	nextCI := ""
	if raw.CIStatus != domain.MergeTrainCINone {
		nextCI = string(domain.MergeTrainCIStale)
	}
	nextStale := staleReason
	if raw.StaleReason == domain.MergeTrainReasonMRReopened {
		nextStale = domain.MergeTrainReasonMRReopened
	}
	if _, err := tx.ExecContext(ctx, `UPDATE merge_train_items
		SET state='queued', wait_reason='', block_reason='', stale_reason=?,
		    checks_passed=0, checks_summary='', review_passed=0, review_ref='',
		    epic_check_passed=0, epic_check_summary='', epic_review_passed=0, epic_review_ref='',
		    ci_status=?, ci_base_revision='', ci_head_revision='', ci_summary='',
		    ci_started_at=NULL, queue_wait_started_at=?,
		    version=version+1, updated_at=?
		WHERE id=? AND version=?`,
		nextStale, nextCI, nowStr, nowStr, itemID, raw.Version,
	); err != nil {
		return domain.MergeTrainItem{}, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE merge_train_attempts
		SET outcome='stale', invalidated_reason=?, finished_at=coalesce(finished_at,?)
		WHERE item_id=? AND candidate_gen=? AND outcome IN ('running','passed')`,
		staleReason, nowStr, itemID, raw.CandidateGen,
	); err != nil {
		return domain.MergeTrainItem{}, err
	}
	it, err := loadEnrichedMergeTrainItemTx(ctx, tx, itemID, false, now)
	if err != nil {
		return domain.MergeTrainItem{}, err
	}
	return it, tx.Commit()
}

// TransitionMergeTrainWaiting records an explicit waiting/blocked outcome when
// external permissions or capabilities prevent advancing (e.g. manual merge).
func validateTransitionMergeTrainWaitingTx(ctx context.Context, tx *sql.Tx, raw domain.MergeTrainItem, candidateGen int64, state domain.MergeTrainItemState) error {
	if raw.State.IsTerminal() || raw.State == domain.MergeTrainStateReconcileRequired {
		return domain.Conflict("cannot transition item in state " + string(raw.State))
	}
	if candidateGen > 0 && raw.CandidateGen != candidateGen {
		return domain.Conflict("merge train candidate generation changed")
	}
	if state == domain.MergeTrainStateAwaitingManualMerge {
		eligibleSource := raw.State == domain.MergeTrainStateVerifying ||
			raw.State == domain.MergeTrainStatePublishing ||
			raw.State == domain.MergeTrainStateMROpenCIPending ||
			raw.State == domain.MergeTrainStateAwaitingManualMerge
		verified, err := isMergeTrainCandidateVerifiedTx(ctx, tx, raw)
		if err != nil {
			return err
		}
		if !eligibleSource || !verified {
			return domain.Conflict("cannot enter awaiting_manual_merge from unverified or ineligible state " + string(raw.State))
		}
	}
	return nil
}

func resolveWaitingMRStateAndBlock(raw domain.MergeTrainItem, blockReason string) (domain.MergeTrainMRState, string) {
	nextMRState := raw.MRState
	nextBlock := blockReason
	if blockReason == domain.MergeTrainReasonMRClosedUnmerged && raw.MRID != "" {
		nextMRState = domain.MergeTrainMRStateClosed
	}
	if blockReason == domain.MergeTrainReasonMRAlreadyMerged && raw.MRID != "" {
		nextMRState = domain.MergeTrainMRStateMerged
		if raw.State == domain.MergeTrainStateNeedsDecision && raw.BlockReason != "" {
			nextBlock = raw.BlockReason
		}
	}
	return nextMRState, nextBlock
}

func (s *Store) TransitionMergeTrainWaiting(ctx context.Context, itemID string, candidateGen int64, state domain.MergeTrainItemState, waitReason, blockReason string) (domain.MergeTrainItem, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.MergeTrainItem{}, err
	}
	defer func() { _ = tx.Rollback() }()
	raw, err := loadRawMergeTrainItemTx(ctx, tx, itemID)
	if err != nil {
		return domain.MergeTrainItem{}, err
	}
	if !raw.State.IsActiveExecution() {
		if err := writableProjectTx(ctx, tx, raw.ProjectID); err != nil {
			return domain.MergeTrainItem{}, err
		}
	}
	if err := validateTransitionMergeTrainWaitingTx(ctx, tx, raw, candidateGen, state); err != nil {
		return domain.MergeTrainItem{}, err
	}
	now := s.acpNow()
	nowStr := now.Format(time.RFC3339Nano)
	waitStarted := ""
	if state == domain.MergeTrainStateQueued {
		waitStarted = nowStr
	}
	nextMRState, nextBlock := resolveWaitingMRStateAndBlock(raw, blockReason)
	if _, err := tx.ExecContext(ctx, `UPDATE merge_train_items
		SET state=?, wait_reason=?, block_reason=?, mr_state=?, ci_started_at=NULL,
		    queue_wait_started_at=CASE WHEN ?!='' THEN ? ELSE queue_wait_started_at END,
		    version=version+1, updated_at=?
		WHERE id=? AND version=?`,
		string(state), waitReason, nextBlock, string(nextMRState), waitStarted, nullable(waitStarted), nowStr, itemID, raw.Version,
	); err != nil {
		return domain.MergeTrainItem{}, err
	}
	it, err := loadEnrichedMergeTrainItemTx(ctx, tx, itemID, false, now)
	if err != nil {
		return domain.MergeTrainItem{}, err
	}
	return it, tx.Commit()
}

func validateMergeTrainIntentGuardFields(raw domain.MergeTrainItem, in BeginMergeTrainIntentInput) error {
	if raw.State.IsTerminal() || raw.State == domain.MergeTrainStateReconcileRequired {
		return domain.Conflict("cannot begin external intent while item is " + string(raw.State))
	}
	if in.ExpectedVersion > 0 && raw.Version != in.ExpectedVersion {
		return domain.Conflict("merge train item version changed before external action")
	}
	if raw.CandidateGen != in.CandidateGen || raw.BaseRevision != in.ExpectedBaseRevision || raw.AssembledRevision != in.ExpectedHeadRevision ||
		!validRevision(raw.BaseRevision) || !validRevision(raw.AssembledRevision) {
		return domain.Conflict("merge train candidate revisions changed before external action")
	}
	if in.ExpectedApprovalVer > 0 && raw.ApprovalVersion != in.ExpectedApprovalVer {
		return domain.Conflict("merge train approval version changed before external action")
	}
	return nil
}

func validateBeginMergeTrainIntentTx(ctx context.Context, tx *sql.Tx, raw domain.MergeTrainItem, in BeginMergeTrainIntentInput) error {
	if err := writableProjectTx(ctx, tx, raw.ProjectID); err != nil {
		return err
	}
	var srcRoot, curRoot string
	if err := tx.QueryRowContext(ctx,
		`SELECT coalesce(m.source_project_root,''), p.root_path
		 FROM merge_train_items m JOIN projects p ON p.id=m.project_id
		 WHERE m.id=?`,
		raw.ID,
	).Scan(&srcRoot, &curRoot); err != nil {
		return err
	}
	if srcRoot != "" && srcRoot != curRoot {
		return domain.Conflict("project root changed since merge train item was enqueued")
	}
	if err := validateMergeTrainIntentGuardFields(raw, in); err != nil {
		return err
	}
	if err := validateVerifiedCandidateForIntentTx(ctx, tx, raw, in.Action); err != nil {
		return err
	}
	if raw.DeliveryGroupID != "" {
		allowed, err := isMergeTrainGroupAllowedNowTx(ctx, tx, raw.DeliveryGroupID)
		if err != nil {
			return err
		}
		if !allowed {
			return domain.Conflict("delivery group strategy separate_prs is disabled by current project grouping policy")
		}
	}
	eff, err := effectiveDeliveryPermissionsForMergeTrainItemTx(ctx, tx, raw.ID, raw.ProjectID, raw.CurrentRequestID)
	if err != nil {
		return err
	}
	reqAction := domain.DeliveryActionForIntent(in.Action)
	if !eff.Allows(reqAction) {
		return &domain.Error{
			Code:    "forbidden",
			Message: "delivery permission " + string(reqAction) + " is disallowed by current policy",
		}
	}
	if in.Action == domain.MergeTrainIntentMergeMR {
		if err := validateMergeMRPreconditionsTx(ctx, tx, raw); err != nil {
			return err
		}
	} else {
		if err := validatePublishIntentPreconditionsTx(ctx, tx, raw, in.DeferredGroupCauses, in.BackedOffItemIDs); err != nil {
			return err
		}
	}
	var openCnt int
	if err := tx.QueryRowContext(ctx,
		"SELECT count(*) FROM merge_train_intents WHERE item_id=? AND state IN ('in_progress','unknown')",
		raw.ID,
	).Scan(&openCnt); err != nil {
		return err
	}
	if openCnt > 0 {
		return domain.Conflict("merge train item has an active or unknown external intent requiring reconciliation")
	}
	return nil
}

func validateItemStateForIntent(state domain.MergeTrainItemState, action domain.MergeTrainIntentAction) error {
	switch action {
	case domain.MergeTrainIntentPublishBranch, domain.MergeTrainIntentUpsertMR:
		if state != domain.MergeTrainStateVerifying &&
			state != domain.MergeTrainStatePublishing &&
			state != domain.MergeTrainStateAwaitingManualMerge {
			return domain.Conflict("cannot publish or upsert MR from state " + string(state))
		}
	case domain.MergeTrainIntentMergeMR:
		if state != domain.MergeTrainStateMROpenCIPending &&
			state != domain.MergeTrainStateAwaitingManualMerge &&
			state != domain.MergeTrainStateMerging {
			return domain.Conflict("cannot merge MR from state " + string(state))
		}
	}
	return nil
}

func validateVerifiedCandidateForIntentTx(ctx context.Context, tx *sql.Tx, raw domain.MergeTrainItem, action domain.MergeTrainIntentAction) error {
	if err := validateItemStateForIntent(raw.State, action); err != nil {
		return err
	}
	req, err := loadWorkRequestTx(ctx, tx, raw.CurrentRequestID)
	if err != nil {
		return err
	}
	reviewRequired, err := effectiveMergeTrainReviewRequiredTx(ctx, tx, raw.ID, req, raw.ReviewRequired)
	if err != nil {
		return err
	}
	if !raw.ChecksPassed || (reviewRequired && !raw.ReviewPassed) {
		return domain.Conflict("external delivery requires passed checks and mandatory review on current candidate")
	}
	if raw.EpicCheckRequired {
		if raw.PlanFinalCheckProfile == "" && !reviewRequired {
			return domain.Conflict("final plan candidate requires a configured cross-task check profile or mandatory final review")
		}
		if raw.PlanFinalCheckProfile != "" && !raw.EpicCheckPassed {
			return domain.Conflict("external delivery requires passed cross-task plan acceptance check")
		}
		if reviewRequired && !raw.EpicReviewPassed {
			return domain.Conflict("external delivery requires passed final plan interaction review")
		}
	}
	return nil
}

func latestSucceededPublishHeadTx(ctx context.Context, tx *sql.Tx, itemID string) (string, error) {
	if itemID == "" {
		return "", nil
	}
	var head string
	err := tx.QueryRowContext(ctx, `SELECT expected_head_revision FROM merge_train_intents
		WHERE item_id=? AND action='publish_branch' AND state='succeeded'
		ORDER BY seq DESC LIMIT 1`,
		itemID,
	).Scan(&head)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return head, err
}

func hasSucceededPublishIntentTx(ctx context.Context, tx *sql.Tx, itemID string, candidateGen int64, baseRev, headRev string) (bool, error) {
	if itemID == "" || candidateGen <= 0 || baseRev == "" || headRev == "" {
		return false, nil
	}
	var cnt int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM merge_train_intents
		WHERE item_id=? AND action='publish_branch' AND state='succeeded'
		  AND candidate_gen=? AND expected_base_revision=? AND expected_head_revision=?`,
		itemID, candidateGen, baseRev, headRev,
	).Scan(&cnt); err != nil {
		return false, err
	}
	return cnt > 0, nil
}

func isUnpublishedManualWaitReason(waitReason string) bool {
	return waitReason == domain.MergeTrainReasonPublishPermissionMissing ||
		waitReason == domain.MergeTrainReasonCreateMRPermissionMiss
}

func isEarlierFIFO(enqA string, seqA int64, enqB string, seqB int64) bool {
	return enqA < enqB || (enqA == enqB && seqA < seqB)
}

func canUnpublishedWaiterResumeTx(
	ctx context.Context,
	tx *sql.Tx,
	itemID, projectID, reqID, waitReason string,
	candidateGen int64,
	baseRev, assembledRev string,
) (bool, error) {
	eff, err := effectiveDeliveryPermissionsForMergeTrainItemTx(ctx, tx, itemID, projectID, reqID)
	if err != nil {
		return false, err
	}
	if waitReason == domain.MergeTrainReasonPublishPermissionMissing {
		return eff.PublishBranch, nil
	}
	if waitReason != domain.MergeTrainReasonCreateMRPermissionMiss || !eff.CreatePullRequest {
		return false, nil
	}
	if eff.PublishBranch {
		return true, nil
	}
	return hasSucceededPublishIntentTx(ctx, tx, itemID, candidateGen, baseRev, assembledRev)
}

func otherPublishWaiterBlocksTx(ctx context.Context, tx *sql.Tx, raw domain.MergeTrainItem, deferredGroupCauses map[string][]string, backedOffIDs []string) (bool, error) {
	rows, err := tx.QueryContext(ctx, `SELECT m.id, m.project_id, m.current_request_id, m.state, m.wait_reason, m.mr_id, coalesce(m.delivery_group_id,''), m.enqueued_at, m.seq, m.candidate_gen, m.base_revision, m.assembled_revision,
		CASE WHEN EXISTS (
			SELECT 1 FROM merge_train_intents i
			WHERE i.item_id=m.id AND i.action='publish_branch' AND i.state='succeeded'
		) THEN 1 ELSE 0 END
		FROM merge_train_items m
		JOIN projects p ON p.id=m.project_id
		WHERE m.repo_queue_key=? AND m.target_branch=? AND m.id!=? AND p.archived=0
		  AND (m.state IN ('assembling','verifying','publishing','merging','mr_open_ci_pending')
		       OR (m.state='awaiting_manual_merge' AND m.wait_reason!=?))`,
		raw.RepoQueueKey, raw.TargetBranch, raw.ID, domain.MergeTrainReasonExternalDeliveryDisabled,
	)
	if err != nil {
		return false, err
	}
	type otherActive struct {
		id, projectID, reqID, state, waitReason, mrID, groupID, enqueuedAt string
		seq, candidateGen                                                  int64
		baseRev, assembledRev                                              string
		hasPublishedBranch                                                 bool
	}
	var others []otherActive
	for rows.Next() {
		var o otherActive
		var pubInt int
		if err := rows.Scan(&o.id, &o.projectID, &o.reqID, &o.state, &o.waitReason, &o.mrID, &o.groupID, &o.enqueuedAt, &o.seq, &o.candidateGen, &o.baseRev, &o.assembledRev, &pubInt); err != nil {
			_ = rows.Close()
			return false, err
		}
		o.hasPublishedBranch = pubInt != 0
		others = append(others, o)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return false, err
	}
	_ = rows.Close()
	for _, o := range others {
		if domain.MergeTrainItemState(o.state).IsActiveExecution() {
			return true, nil
		}
		if isBackedOffUnpublishedWaiter(o.state, o.waitReason, o.mrID, o.hasPublishedBranch, o.id, backedOffIDs) {
			continue
		}
		if hasOtherDeferredGroupCause(deferredGroupCauses, o.groupID, o.id) {
			continue
		}
		if blocked, err := hasBlockedGroupSiblingTx(ctx, tx, o.groupID, o.id); err != nil {
			return false, err
		} else if blocked {
			continue
		}
		if o.state != string(domain.MergeTrainStateAwaitingManualMerge) || !isUnpublishedManualWaitReason(o.waitReason) {
			return true, nil
		}
		if !isEarlierFIFO(o.enqueuedAt, o.seq, raw.EnqueuedAt, raw.Seq) {
			continue
		}
		canResumeEarlier, err := canUnpublishedWaiterResumeTx(ctx, tx, o.id, o.projectID, o.reqID, o.waitReason, o.candidateGen, o.baseRev, o.assembledRev)
		if err != nil {
			return false, err
		}
		if canResumeEarlier {
			return true, nil
		}
	}
	return false, nil
}

func validatePublishIntentPreconditionsTx(ctx context.Context, tx *sql.Tx, raw domain.MergeTrainItem, deferredGroupCauses map[string][]string, backedOffIDs []string) error {
	if frozen, err := isQueueFrozenByMergeIntentTx(ctx, tx, raw.RepoQueueKey, raw.TargetBranch); err != nil {
		return err
	} else if frozen {
		if raw.State == domain.MergeTrainStateAwaitingManualMerge {
			return ErrMergeTrainPublishDeferred
		}
		return domain.Conflict("queue is frozen by an in-progress or unknown merge_mr intent")
	}
	if blockedSibling, err := hasBlockedGroupSiblingTx(ctx, tx, raw.DeliveryGroupID, raw.ID); err != nil {
		return err
	} else if blockedSibling {
		if raw.State == domain.MergeTrainStateAwaitingManualMerge {
			return ErrMergeTrainPublishDeferred
		}
		return domain.Conflict("cannot publish delivery group item while sibling requires reconciliation or has an unresolved merged MR")
	}
	if raw.State == domain.MergeTrainStateAwaitingManualMerge {
		if blocked, err := otherPublishWaiterBlocksTx(ctx, tx, raw, deferredGroupCauses, backedOffIDs); err != nil {
			return err
		} else if blocked {
			return ErrMergeTrainPublishDeferred
		}
		isFinal, err := isFinalPlanCandidateTx(ctx, tx, raw)
		if err != nil {
			return err
		}
		if isFinal && !raw.EpicCheckRequired {
			return domain.Conflict("final plan candidate requires cross-task plan verification before publish")
		}
	}
	return nil
}

func validateMergeMRPreconditionsTx(ctx context.Context, tx *sql.Tx, raw domain.MergeTrainItem) error {
	if frozen, err := isQueueFrozenByMergeIntentTx(ctx, tx, raw.RepoQueueKey, raw.TargetBranch); err != nil {
		return err
	} else if frozen {
		return domain.Conflict("queue is frozen by an in-progress or unknown merge_mr intent")
	}
	if blockedSibling, err := hasBlockedGroupSiblingTx(ctx, tx, raw.DeliveryGroupID, raw.ID); err != nil {
		return err
	} else if blockedSibling {
		return domain.Conflict("cannot merge delivery group item while sibling requires reconciliation or has an unresolved merged MR")
	}
	isFinal, err := isFinalPlanCandidateTx(ctx, tx, raw)
	if err != nil {
		return err
	}
	if isFinal && !raw.EpicCheckRequired {
		return domain.Conflict("final plan candidate requires cross-task plan verification before merge")
	}
	if raw.CIStatus != domain.MergeTrainCIPassed || raw.CIBaseRevision != raw.BaseRevision || raw.CIHeadRevision != raw.AssembledRevision {
		return domain.Conflict("merge requires passed CI on exact verified base and head revisions")
	}
	var conflictCnt int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM merge_train_items
		WHERE repo_queue_key=? AND target_branch=? AND id!=? AND state IN ('assembling','verifying','publishing','merging')`,
		raw.RepoQueueKey, raw.TargetBranch, raw.ID,
	).Scan(&conflictCnt); err != nil {
		return err
	}
	if conflictCnt > 0 {
		return domain.Conflict("another candidate is active in this queue")
	}
	return nil
}

// CountMergeTrainNotAppliedIntents returns how many prior intents for the exact
// (itemID, candidateGen, action) ended in state='not_applied', allowing safe
// derivation of a fresh deterministic retry key when resuming the same
// verified candidate generation after confirmed non-application.
func (s *Store) CountMergeTrainNotAppliedIntents(ctx context.Context, itemID string, candidateGen int64, action domain.MergeTrainIntentAction) (int, error) {
	if !observerUUID(itemID) || candidateGen < 1 || !domain.ValidMergeTrainIntentAction(action) {
		return 0, domain.Invalid("canonical item, positive candidate_gen, and valid action required")
	}
	var cnt int
	err := s.db.QueryRowContext(ctx,
		"SELECT count(*) FROM merge_train_intents WHERE item_id=? AND candidate_gen=? AND action=? AND state='not_applied'",
		itemID, candidateGen, string(action),
	).Scan(&cnt)
	return cnt, err
}

// BeginMergeTrainIntent atomically verifies current Epic 8 permissions,
// approval_version, exact candidate revisions, and absence of open/unknown
// intents, writes a durable in_progress intent, and commits BEFORE target I/O.
func (s *Store) BeginMergeTrainIntent(ctx context.Context, in BeginMergeTrainIntentInput) (domain.MergeTrainIntent, bool, error) {
	if !observerUUID(in.ItemID) || !observerUUID(in.IntentKey) || !domain.ValidMergeTrainIntentAction(in.Action) {
		return domain.MergeTrainIntent{}, false, domain.Invalid("canonical item, intent_key, and action required")
	}
	cleanMRURL, ok := domain.CanonicalPublicMRURL(in.MRURL)
	if !ok {
		return domain.MergeTrainIntent{}, false, domain.Invalid("mr_url must be a valid http(s) URL")
	}
	in.MRURL = cleanMRURL
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.MergeTrainIntent{}, false, err
	}
	defer func() { _ = tx.Rollback() }()

	var existingID string
	err = tx.QueryRowContext(ctx, "SELECT id FROM merge_train_intents WHERE intent_key=?", in.IntentKey).Scan(&existingID)
	if err == nil {
		ex, loadErr := loadMergeTrainIntentByIDTx(ctx, tx, existingID)
		if loadErr != nil {
			return domain.MergeTrainIntent{}, false, loadErr
		}
		return ex, true, tx.Commit()
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return domain.MergeTrainIntent{}, false, err
	}

	raw, err := loadRawMergeTrainItemTx(ctx, tx, in.ItemID)
	if err != nil {
		return domain.MergeTrainIntent{}, false, err
	}
	if err := validateBeginMergeTrainIntentTx(ctx, tx, raw, in); err != nil {
		return domain.MergeTrainIntent{}, false, err
	}

	nowStr := s.acpNow().Format(time.RFC3339Nano)
	nextItemState := domain.MergeTrainStatePublishing
	if in.Action == domain.MergeTrainIntentMergeMR {
		nextItemState = domain.MergeTrainStateMerging
	}
	if _, err := tx.ExecContext(ctx, `UPDATE merge_train_items
		SET state=?, wait_reason='', block_reason='', version=version+1, updated_at=?
		WHERE id=? AND version=?`,
		string(nextItemState), nowStr, raw.ID, raw.Version,
	); err != nil {
		return domain.MergeTrainIntent{}, false, err
	}
	intentID := uuid.NewV4().String()
	if _, err := tx.ExecContext(ctx, `INSERT INTO merge_train_intents(
		id,item_id,project_id,action,intent_key,candidate_gen,state,
		expected_base_revision,expected_head_revision,mr_id,mr_iid,mr_url,version,started_at
	) VALUES(?,?,?,?,?,?,'in_progress',?,?,?,?,?,1,?)`,
		intentID, raw.ID, raw.ProjectID, string(in.Action), in.IntentKey, in.CandidateGen,
		in.ExpectedBaseRevision, in.ExpectedHeadRevision, in.MRID, in.MRIID, in.MRURL, nowStr,
	); err != nil {
		return domain.MergeTrainIntent{}, false, err
	}
	intent, err := loadMergeTrainIntentByIDTx(ctx, tx, intentID)
	if err != nil {
		return domain.MergeTrainIntent{}, false, err
	}
	return intent, false, tx.Commit()
}

// FinishMergeTrainIntent records the post-I/O result of an in_progress intent
// and advances item state, dependent items, and target_branch flow units.
func (s *Store) FinishMergeTrainIntent(ctx context.Context, intentID string, in FinishMergeTrainIntentInput) (domain.MergeTrainItem, domain.MergeTrainIntent, error) {
	in.MRID = strings.TrimSpace(in.MRID)
	in.MRIID = strings.TrimSpace(in.MRIID)
	in.ExternalRef = strings.TrimSpace(in.ExternalRef)
	in.MergedRevision = strings.TrimSpace(in.MergedRevision)
	cleanMRURL, ok := domain.CanonicalPublicMRURL(in.MRURL)
	if !ok {
		return domain.MergeTrainItem{}, domain.MergeTrainIntent{}, domain.Invalid("mr_url must be a valid http(s) URL")
	}
	in.MRURL = cleanMRURL
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.MergeTrainItem{}, domain.MergeTrainIntent{}, err
	}
	defer func() { _ = tx.Rollback() }()
	intent, err := loadMergeTrainIntentByIDTx(ctx, tx, intentID)
	if err != nil {
		return domain.MergeTrainItem{}, domain.MergeTrainIntent{}, err
	}
	if intent.State != domain.RevisionDeliveryStateInProgress {
		return domain.MergeTrainItem{}, domain.MergeTrainIntent{}, domain.Conflict("merge train intent is not in_progress")
	}
	item, err := loadRawMergeTrainItemTx(ctx, tx, intent.ItemID)
	if err != nil {
		return domain.MergeTrainItem{}, domain.MergeTrainIntent{}, err
	}
	if err := validateFencedMRIdentity(item, intent, in); err != nil {
		return domain.MergeTrainItem{}, domain.MergeTrainIntent{}, err
	}
	now := s.acpNow()
	nowStr := now.Format(time.RFC3339Nano)
	if err := applyIntentOutcomeTx(ctx, tx, item, intent, in, "", "", nowStr); err != nil {
		return domain.MergeTrainItem{}, domain.MergeTrainIntent{}, err
	}
	updatedIntent, err := loadMergeTrainIntentByIDTx(ctx, tx, intentID)
	if err != nil {
		return domain.MergeTrainItem{}, domain.MergeTrainIntent{}, err
	}
	updatedItem, err := loadEnrichedMergeTrainItemTx(ctx, tx, item.ID, true, now)
	if err != nil {
		return domain.MergeTrainItem{}, domain.MergeTrainIntent{}, err
	}
	return updatedItem, updatedIntent, tx.Commit()
}

func computeCIElapsed(ciStarted string, ciStatus domain.MergeTrainCIStatus, now time.Time, nowStr string) (int64, string) {
	if ciStatus == domain.MergeTrainCIPending || ciStatus == domain.MergeTrainCIRunning {
		if ciStarted == "" {
			return 0, nowStr
		}
		return 0, ciStarted
	}
	return elapsedMSSince(ciStarted, now), ""
}

func validateMergeTrainObservationGuard(raw domain.MergeTrainItem, in RecordMergeTrainObservationInput) error {
	allowedNeedsRework := raw.State == domain.MergeTrainStateNeedsRework &&
		(in.NextState == domain.MergeTrainStateMerged || in.NextState == domain.MergeTrainStateNeedsDecision)
	if raw.State != domain.MergeTrainStateMROpenCIPending &&
		raw.State != domain.MergeTrainStateAwaitingManualMerge &&
		!allowedNeedsRework {
		return domain.Conflict("cannot record observation while item is " + string(raw.State))
	}
	if in.ExpectedVersion > 0 && raw.Version != in.ExpectedVersion {
		return domain.Conflict("merge train item version changed during observation")
	}
	if in.ExpectedRequestID != "" && raw.CurrentRequestID != in.ExpectedRequestID {
		return domain.Conflict("merge train request changed during observation")
	}
	if in.ExpectedApprovalVersion > 0 && raw.ApprovalVersion != in.ExpectedApprovalVersion {
		return domain.Conflict("merge train approval version changed during observation")
	}
	if in.CandidateGen > 0 && raw.CandidateGen != in.CandidateGen {
		return domain.Conflict("merge train candidate generation changed")
	}
	return nil
}

func isMergeTrainCandidateVerifiedTx(ctx context.Context, tx *sql.Tx, raw domain.MergeTrainItem) (bool, error) {
	req, err := loadWorkRequestTx(ctx, tx, raw.CurrentRequestID)
	if err != nil {
		return false, err
	}
	reviewRequired, err := effectiveMergeTrainReviewRequiredTx(ctx, tx, raw.ID, req, raw.ReviewRequired)
	if err != nil {
		return false, err
	}
	if !raw.ChecksPassed || (reviewRequired && !raw.ReviewPassed) {
		return false, nil
	}
	if raw.EpicCheckRequired {
		if raw.PlanFinalCheckProfile == "" && !reviewRequired {
			return false, nil
		}
		if raw.PlanFinalCheckProfile != "" && !raw.EpicCheckPassed {
			return false, nil
		}
		if reviewRequired && !raw.EpicReviewPassed {
			return false, nil
		}
	}
	return true, nil
}

// RecordMergeTrainObservation records read-only MR/CI status on an item.
func (s *Store) RecordMergeTrainObservation(ctx context.Context, itemID string, in RecordMergeTrainObservationInput) (domain.MergeTrainItem, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.MergeTrainItem{}, err
	}
	defer func() { _ = tx.Rollback() }()
	raw, _, ciStarted, err := loadRawMergeTrainItemWithTimersTx(ctx, tx, itemID)
	if err != nil {
		return domain.MergeTrainItem{}, err
	}
	if err := writableProjectTx(ctx, tx, raw.ProjectID); err != nil {
		return domain.MergeTrainItem{}, err
	}
	if err := ensureMergeTrainProjectRootMatchesTx(ctx, tx, itemID, raw.ProjectID); err != nil {
		return domain.MergeTrainItem{}, err
	}
	if err := validateMergeTrainObservationGuard(raw, in); err != nil {
		return domain.MergeTrainItem{}, err
	}
	now := s.acpNow()
	nowStr := now.Format(time.RFC3339Nano)
	addCIMS, nextCIStarted := computeCIElapsed(ciStarted, in.CIStatus, now, nowStr)

	if in.NextState == domain.MergeTrainStateMerged {
		if !validMergedRevisionForItem(raw, in.MergedRevision) {
			return domain.MergeTrainItem{}, domain.Invalid("canonical merged_revision matching candidate object format required")
		}
		if verified, err := isMergeTrainCandidateVerifiedTx(ctx, tx, raw); err != nil {
			return domain.MergeTrainItem{}, err
		} else if !verified {
			return domain.MergeTrainItem{}, domain.Conflict("cannot mark unverified candidate merged")
		}
		if err := markMergeTrainItemMergedTx(ctx, tx, raw, in.MergedRevision, addCIMS, nowStr); err != nil {
			return domain.MergeTrainItem{}, err
		}
		it, err := loadEnrichedMergeTrainItemTx(ctx, tx, itemID, true, now)
		if err != nil {
			return domain.MergeTrainItem{}, err
		}
		return it, tx.Commit()
	}

	nextWaitStarted := ""
	if in.NextState == domain.MergeTrainStateQueued {
		nextWaitStarted = nowStr
	}
	if _, err := tx.ExecContext(ctx, `UPDATE merge_train_items
		SET state=?, wait_reason=?, block_reason=?, stale_reason=?,
		    mr_state=CASE WHEN ?!='' THEN ? ELSE mr_state END,
		    ci_status=?, ci_base_revision=?, ci_head_revision=?, ci_summary=?,
		    ci_ms=ci_ms+?, ci_started_at=?, queue_wait_started_at=?,
		    version=version+1, updated_at=?
		WHERE id=? AND version=?`,
		string(in.NextState), in.WaitReason, in.BlockReason, in.StaleReason,
		string(in.MRState), string(in.MRState),
		string(in.CIStatus), in.BaseRevision, in.HeadRevision, in.CISummary,
		addCIMS, nullable(nextCIStarted), nullable(nextWaitStarted), nowStr,
		itemID, raw.Version,
	); err != nil {
		return domain.MergeTrainItem{}, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE merge_train_attempts
		SET ci_status=?, ci_summary=?, ci_ms=ci_ms+?,
		    outcome=CASE WHEN ?='failed' THEN 'failed' WHEN ?='stale' THEN 'stale' ELSE outcome END,
		    invalidated_reason=CASE WHEN ?!='' THEN ? ELSE invalidated_reason END
		WHERE item_id=? AND candidate_gen=?`,
		string(in.CIStatus), in.CISummary, addCIMS,
		string(in.CIStatus), string(in.CIStatus),
		in.StaleReason, in.StaleReason,
		itemID, raw.CandidateGen,
	); err != nil {
		return domain.MergeTrainItem{}, err
	}
	it, err := loadEnrichedMergeTrainItemTx(ctx, tx, itemID, true, now)
	if err != nil {
		return domain.MergeTrainItem{}, err
	}
	return it, tx.Commit()
}

func validateResolveIntentInput(itemID, intentID, key string, in ResolveMergeTrainIntentInput) (string, error) {
	if err := domain.AuthorizeMergeTrainActor(in.Actor); err != nil {
		return "", err
	}
	if !observerUUID(itemID) || !observerUUID(intentID) || !observerUUID(key) {
		return "", domain.Invalid("canonical item, intent, and idempotency UUIDs required")
	}
	if in.ExpectedVersion < 1 || !domain.ValidRevisionDeliveryResolution(in.Resolution) {
		return "", domain.Invalid("valid expected_version and resolution required")
	}
	reason := strings.TrimSpace(in.Reason)
	if reason == "" || len(reason) > 1024 {
		return "", domain.Invalid("non-empty reason up to 1024 bytes required")
	}
	if in.MergedRevision != "" && !validNonZeroRevision(in.MergedRevision) {
		return "", domain.Invalid("canonical non-zero merged_revision required")
	}
	if _, ok := domain.CanonicalPublicMRURL(in.MRURL); !ok {
		return "", domain.Invalid("mr_url must be a valid http(s) URL")
	}
	for _, ref := range []string{in.MRID, in.MRIID, in.ExternalRef} {
		if trimmed := strings.TrimSpace(ref); trimmed != "" && !domain.ValidDeliveryExternalRef(trimmed) {
			return "", domain.Invalid("invalid MR or external reference")
		}
	}
	return reason, nil
}

func validateResolvedSucceededIntent(item domain.MergeTrainItem, intent domain.MergeTrainIntent, fin FinishMergeTrainIntentInput) error {
	if item.CandidateGen != intent.CandidateGen ||
		item.BaseRevision != intent.ExpectedBaseRevision ||
		item.AssembledRevision != intent.ExpectedHeadRevision ||
		(item.MRID != "" && intent.MRID != "" && item.MRID != intent.MRID) {
		return domain.Conflict("merge train item state or revisions disagree with fenced intent")
	}
	if intent.Action == domain.MergeTrainIntentPublishBranch && fin.MergedRevision != "" {
		return domain.Invalid("merged_revision is not allowed for publish_branch")
	}
	if intent.Action == domain.MergeTrainIntentMergeMR && !validMergedRevisionForItem(item, fin.MergedRevision) {
		return domain.Invalid("confirm_succeeded for merge_mr requires canonical merged_revision matching candidate object format")
	}
	if intent.Action == domain.MergeTrainIntentUpsertMR {
		if strings.TrimSpace(fin.MRID) == "" {
			return domain.Invalid("confirm_succeeded for upsert_mr requires non-empty mr_id")
		}
		if fin.MergedRevision != "" && !validMergedRevisionForItem(item, fin.MergedRevision) {
			return domain.Invalid("confirm_succeeded for upsert_mr with merged_revision requires canonical revision matching candidate object format")
		}
	}
	return nil
}

func validateFencedMRIdentity(item domain.MergeTrainItem, intent domain.MergeTrainIntent, fin FinishMergeTrainIntentInput) error {
	fencedMRID := firstNonEmpty(intent.MRID, item.MRID)
	fencedMRIID := firstNonEmpty(intent.MRIID, item.MRIID)
	fencedMRURL, _ := domain.CanonicalPublicMRURL(firstNonEmpty(intent.MRURL, item.MRURL))
	finMRURL, ok := domain.CanonicalPublicMRURL(fin.MRURL)
	if !ok {
		return domain.Invalid("mr_url must be a valid http(s) URL")
	}
	if fencedMRID != "" && fin.MRID != "" && fin.MRID != fencedMRID {
		return domain.Conflict("supplied mr_id disagrees with fenced intent mr_id")
	}
	if fencedMRIID != "" && fin.MRIID != "" && fin.MRIID != fencedMRIID {
		return domain.Conflict("supplied mr_iid disagrees with fenced intent mr_iid")
	}
	if fencedMRURL != "" && finMRURL != "" && finMRURL != fencedMRURL {
		return domain.Conflict("supplied mr_url disagrees with fenced intent mr_url")
	}
	return nil
}

func validateNotAppliedResolveEvidence(item domain.MergeTrainItem, intent domain.MergeTrainIntent, fin FinishMergeTrainIntentInput) error {
	if fin.MergedRevision != "" || fin.ExternalRef != "" {
		return domain.Invalid("merged_revision and external_ref are only allowed for confirm_succeeded")
	}
	fencedMRID := firstNonEmpty(intent.MRID, item.MRID)
	if fencedMRID == "" && (fin.MRID != "" || fin.MRIID != "" || fin.MRURL != "") {
		return domain.Conflict("supplied MR identity disagrees with fenced intent without MR")
	}
	if fin.MRIID != "" && firstNonEmpty(intent.MRIID, item.MRIID) == "" {
		return domain.Conflict("supplied mr_iid disagrees with fenced intent")
	}
	if fin.MRURL != "" && firstNonEmpty(intent.MRURL, item.MRURL) == "" {
		return domain.Conflict("supplied mr_url disagrees with fenced intent")
	}
	return nil
}

func buildResolvedIntentFinishTx(ctx context.Context, tx *sql.Tx, item domain.MergeTrainItem, intent domain.MergeTrainIntent, in ResolveMergeTrainIntentInput, reason string) (FinishMergeTrainIntentInput, error) {
	cleanMRURL, ok := domain.CanonicalPublicMRURL(in.MRURL)
	if !ok {
		return FinishMergeTrainIntentInput{}, domain.Invalid("mr_url must be a valid http(s) URL")
	}
	fin := FinishMergeTrainIntentInput{
		MRID:           strings.TrimSpace(in.MRID),
		MRIID:          strings.TrimSpace(in.MRIID),
		MRURL:          cleanMRURL,
		ExternalRef:    strings.TrimSpace(in.ExternalRef),
		MergedRevision: strings.TrimSpace(in.MergedRevision),
		OutcomeSummary: reason,
	}
	if err := validateFencedMRIdentity(item, intent, fin); err != nil {
		return FinishMergeTrainIntentInput{}, err
	}
	if in.Resolution != domain.RevisionDeliveryResolveConfirmSucceeded {
		if err := validateNotAppliedResolveEvidence(item, intent, fin); err != nil {
			return FinishMergeTrainIntentInput{}, err
		}
		fin.MRID = intent.MRID
		fin.MRIID = intent.MRIID
		fin.MRURL = intent.MRURL
		fin.ExternalRef = intent.ExternalRef
		fin.MergedRevision = ""
		fin.State = domain.RevisionDeliveryStateNotApplied
		fin.FailureReason = reason
		fin.NextItemState = domain.MergeTrainStateQueued
		verified, err := isMergeTrainCandidateVerifiedTx(ctx, tx, item)
		if err != nil {
			return FinishMergeTrainIntentInput{}, err
		}
		if verified {
			switch intent.Action {
			case domain.MergeTrainIntentPublishBranch:
				fin.NextItemState = domain.MergeTrainStateAwaitingManualMerge
				fin.WaitReason = domain.MergeTrainReasonPublishPermissionMissing
			case domain.MergeTrainIntentUpsertMR:
				pubOK, err := hasSucceededPublishIntentTx(ctx, tx, item.ID, item.CandidateGen, item.BaseRevision, item.AssembledRevision)
				if err != nil {
					return FinishMergeTrainIntentInput{}, err
				}
				if pubOK {
					fin.NextItemState = domain.MergeTrainStateAwaitingManualMerge
					fin.WaitReason = domain.MergeTrainReasonCreateMRPermissionMiss
				}
			case domain.MergeTrainIntentMergeMR:
				if item.MRID != "" {
					fin.NextItemState = domain.MergeTrainStateMROpenCIPending
					fin.WaitReason = domain.MergeTrainReasonCIPending
				}
			}
		}
		return fin, nil
	}
	if intent.MRID != "" && fin.MRID == "" {
		fin.MRID = intent.MRID
	}
	if err := validateResolvedSucceededIntent(item, intent, fin); err != nil {
		return FinishMergeTrainIntentInput{}, err
	}
	fin.State = domain.RevisionDeliveryStateSucceeded
	if intent.Action == domain.MergeTrainIntentPublishBranch {
		// Preserve the verified generation and its succeeded publish_branch receipt
		// in non-active awaiting_manual_merge so the worker rechecks base freshness,
		// review requirements, and create_pull_request permission before upserting
		// the MR without pushing again or colliding with one_active_per_queue.
		fin.NextItemState = domain.MergeTrainStateAwaitingManualMerge
		fin.WaitReason = domain.MergeTrainReasonCreateMRPermissionMiss
	}
	return fin, nil
}

func mergeTrainReconcileMutation(itemID, key string) Mutation {
	return Mutation{
		Key:    key,
		Method: mergeTrainActionMethod,
		Path:   "/acp/v1/merge-train/items/" + itemID + "/reconcile",
		Hash: HashDeliveryGroupPayload(struct {
			ItemID string `json:"item_id"`
		}{ItemID: itemID}),
	}
}

// LookupMergeTrainReconcileReceipt returns a previously committed public
// reconcile receipt for (key, itemID) before any new intent inspection occurs.
func (s *Store) LookupMergeTrainReconcileReceipt(ctx context.Context, itemID, key string) (Result, bool, error) {
	if !observerUUID(itemID) || !observerUUID(key) {
		return Result{}, false, domain.Invalid("canonical item and idempotency UUIDs required")
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return Result{}, false, err
	}
	defer func() { _ = tx.Rollback() }()
	res, ok, err := lookupMutationReceiptTx(ctx, tx, mergeTrainReconcileMutation(itemID, key))
	if err != nil {
		return Result{}, false, err
	}
	return res, ok, tx.Commit()
}

// RecordMergeTrainReconcileNoOpReceipt persists the public reconcile receipt
// for a 200 no-op response when no unknown intent exists, ensuring retries with
// the same key replay the original response instead of resolving a later intent.
func (s *Store) RecordMergeTrainReconcileNoOpReceipt(ctx context.Context, itemID, key string, externalEnabled bool) (Result, error) {
	if !observerUUID(itemID) || !observerUUID(key) {
		return Result{}, domain.Invalid("canonical item and idempotency UUIDs required")
	}
	m := mergeTrainReconcileMutation(itemID, key)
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
	detail, err := loadMergeTrainItemDetailTx(ctx, tx, itemID, externalEnabled)
	if err != nil {
		return Result{}, err
	}
	return commitMergeTrainReceiptTx(ctx, tx, m, 200, detail)
}

// ConfirmMergeTrainManualMergeWithReceipt atomically confirms a verified
// manual merge on a needs_decision item with mr_state='merged', promotes any
// remaining group final candidate, and persists the public reconcile receipt.
func (s *Store) ConfirmMergeTrainManualMergeWithReceipt(
	ctx context.Context,
	itemID, key string,
	expectedVersion, candidateGen int64,
	mergedRevision string,
	externalEnabled bool,
) (Result, error) {
	if !observerUUID(itemID) || !observerUUID(key) || !validNonZeroRevision(mergedRevision) {
		return Result{}, domain.Invalid("canonical item, idempotency UUID, and non-zero merged_revision required")
	}
	m := mergeTrainReconcileMutation(itemID, key)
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
	raw, err := loadRawMergeTrainItemTx(ctx, tx, itemID)
	if err != nil {
		return Result{}, err
	}
	if err := writableProjectTx(ctx, tx, raw.ProjectID); err != nil {
		return Result{}, err
	}
	if raw.State != domain.MergeTrainStateNeedsDecision || raw.MRState != domain.MergeTrainMRStateMerged {
		return Result{}, domain.Conflict("item is not awaiting manual merge reconciliation")
	}
	if expectedVersion > 0 && raw.Version != expectedVersion {
		return Result{}, domain.Conflict("merge train item version changed during reconciliation")
	}
	if candidateGen > 0 && raw.CandidateGen != candidateGen {
		return Result{}, domain.Conflict("merge train candidate generation changed during reconciliation")
	}
	if verified, err := isMergeTrainCandidateVerifiedTx(ctx, tx, raw); err != nil {
		return Result{}, err
	} else if !verified {
		return Result{}, domain.Conflict("cannot mark unverified candidate merged")
	}
	nowStr := s.acpNow().Format(time.RFC3339Nano)
	if err := markMergeTrainItemMergedTx(ctx, tx, raw, mergedRevision, 0, nowStr); err != nil {
		return Result{}, err
	}
	detail, err := loadMergeTrainItemDetailTx(ctx, tx, itemID, externalEnabled)
	if err != nil {
		return Result{}, err
	}
	return commitMergeTrainReceiptTx(ctx, tx, m, 200, detail)
}

// ResolveMergeTrainIntent resolves an unknown external intent after read-only
// inspection or explicit owner confirmation, unfreezing the queue when safe.
func (s *Store) ResolveMergeTrainIntent(ctx context.Context, itemID, intentID, key string, in ResolveMergeTrainIntentInput) (Result, error) {
	reason, err := validateResolveIntentInput(itemID, intentID, key, in)
	if err != nil {
		return Result{}, err
	}
	m := Mutation{
		Key:    key,
		Method: mergeTrainResolveMethod,
		Path:   "/acp/v1/merge-train/items/" + itemID + "/intents/" + intentID + "/resolve",
		Hash: HashDeliveryGroupPayload(struct {
			ItemID          string `json:"item_id"`
			IntentID        string `json:"intent_id"`
			ExpectedVersion int64  `json:"expected_version"`
			Resolution      string `json:"resolution"`
			Reason          string `json:"reason"`
			MRID            string `json:"mr_id,omitempty"`
			MRIID           string `json:"mr_iid,omitempty"`
			MRURL           string `json:"mr_url,omitempty"`
			ExternalRef     string `json:"external_ref,omitempty"`
			MergedRevision  string `json:"merged_revision,omitempty"`
		}{itemID, intentID, in.ExpectedVersion, in.Resolution, reason, in.MRID, in.MRIID, in.MRURL, in.ExternalRef, in.MergedRevision}),
	}
	if in.PublicReconcileReceipt {
		m = mergeTrainReconcileMutation(itemID, key)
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
	intent, item, err := loadResolvableMergeTrainIntentTx(ctx, tx, itemID, intentID, in.ExpectedVersion)
	if err != nil {
		return Result{}, err
	}
	fin, err := buildResolvedIntentFinishTx(ctx, tx, item, intent, in, reason)
	if err != nil {
		return Result{}, err
	}
	if err := applyIntentOutcomeTx(ctx, tx, item, intent, fin, in.Resolution, reason, s.acpNow().Format(time.RFC3339Nano)); err != nil {
		return Result{}, err
	}
	detail, err := loadMergeTrainItemDetailTx(ctx, tx, itemID, in.RuntimeExternalDeliveryEnabled)
	if err != nil {
		return Result{}, err
	}
	return commitMergeTrainReceiptTx(ctx, tx, m, 200, detail)
}

func loadResolvableMergeTrainIntentTx(ctx context.Context, tx *sql.Tx, itemID, intentID string, expectedVersion int64) (domain.MergeTrainIntent, domain.MergeTrainItem, error) {
	intent, err := loadMergeTrainIntentByIDTx(ctx, tx, intentID)
	if err != nil {
		return domain.MergeTrainIntent{}, domain.MergeTrainItem{}, err
	}
	if intent.ItemID != itemID {
		return domain.MergeTrainIntent{}, domain.MergeTrainItem{}, &domain.Error{Code: "not_found", Message: "merge train intent not found for item"}
	}
	if intent.State != domain.RevisionDeliveryStateUnknown {
		return domain.MergeTrainIntent{}, domain.MergeTrainItem{}, domain.Conflict("only unknown merge train intents can be resolved")
	}
	if err := domain.CheckVersion(expectedVersion, intent.Version); err != nil {
		return domain.MergeTrainIntent{}, domain.MergeTrainItem{}, err
	}
	item, err := loadRawMergeTrainItemTx(ctx, tx, itemID)
	if err != nil {
		return domain.MergeTrainIntent{}, domain.MergeTrainItem{}, err
	}
	if err := writableProjectTx(ctx, tx, item.ProjectID); err != nil {
		return domain.MergeTrainIntent{}, domain.MergeTrainItem{}, err
	}
	return intent, item, nil
}

func applyIntentOutcomeTx(
	ctx context.Context,
	tx *sql.Tx,
	item domain.MergeTrainItem,
	intent domain.MergeTrainIntent,
	in FinishMergeTrainIntentInput,
	resolution, resolutionReason, nowStr string,
) error {
	mrID := firstNonEmpty(in.MRID, intent.MRID, item.MRID)
	mrIID := firstNonEmpty(in.MRIID, intent.MRIID, item.MRIID)
	mrURL := firstNonEmpty(in.MRURL, intent.MRURL, item.MRURL)
	extRef := firstNonEmpty(in.ExternalRef, mrURL, mrID, intent.ExternalRef)

	var resolvedAt any
	if resolution != "" {
		resolvedAt = nowStr
	}
	if _, err := tx.ExecContext(ctx, `UPDATE merge_train_intents
		SET state=?, mr_id=?, mr_iid=?, mr_url=?, external_ref=?, merged_revision=?,
		    outcome_summary=?, unknown_reason=?, failure_reason=?,
		    resolution=?, resolution_reason=?, version=version+1,
		    finished_at=coalesce(finished_at,?), resolved_at=coalesce(resolved_at,?)
		WHERE id=? AND version=?`,
		in.State, mrID, mrIID, mrURL, extRef, in.MergedRevision,
		in.OutcomeSummary, in.UnknownReason, in.FailureReason,
		resolution, resolutionReason, nowStr, resolvedAt,
		intent.ID, intent.Version,
	); err != nil {
		return err
	}

	switch in.State {
	case domain.RevisionDeliveryStateUnknown:
		blockReason := in.BlockReason
		if blockReason == "" {
			switch intent.Action {
			case domain.MergeTrainIntentPublishBranch:
				blockReason = domain.MergeTrainReasonUnknownPublishOutcome
			case domain.MergeTrainIntentUpsertMR:
				blockReason = domain.MergeTrainReasonUnknownMROutcome
			case domain.MergeTrainIntentMergeMR:
				blockReason = domain.MergeTrainReasonUnknownMergeOutcome
			}
		}
		_, err := tx.ExecContext(ctx, `UPDATE merge_train_items
			SET state='reconcile_required', wait_reason='', block_reason=?,
			    version=version+1, updated_at=?
			WHERE id=?`,
			blockReason, nowStr, item.ID,
		)
		return err

	case domain.RevisionDeliveryStateNotApplied:
		nextState := in.NextItemState
		if nextState == "" {
			nextState = domain.MergeTrainStateQueued
		}
		waitStarted := ""
		if nextState == domain.MergeTrainStateQueued {
			waitStarted = nowStr
		}
		if in.StaleReason != "" {
			nextCI := ""
			if item.CIStatus != domain.MergeTrainCINone {
				nextCI = string(domain.MergeTrainCIStale)
			}
			_, err := tx.ExecContext(ctx, `UPDATE merge_train_items
				SET state=?, wait_reason=?, block_reason=?, stale_reason=?,
				    checks_passed=0, checks_summary='', review_passed=0, review_ref='',
				    epic_check_passed=0, epic_check_summary='', epic_review_passed=0, epic_review_ref='',
				    ci_status=?, ci_base_revision='', ci_head_revision='', ci_summary='', ci_started_at=NULL,
				    queue_wait_started_at=?, version=version+1, updated_at=?
				WHERE id=?`,
				string(nextState), in.WaitReason, in.BlockReason, in.StaleReason,
				nextCI, nullable(waitStarted), nowStr, item.ID,
			)
			return err
		}
		nextMRState := item.MRState
		if in.BlockReason == domain.MergeTrainReasonMRClosedUnmerged && mrID != "" {
			nextMRState = domain.MergeTrainMRStateClosed
		}
		_, err := tx.ExecContext(ctx, `UPDATE merge_train_items
			SET state=?, wait_reason=?, block_reason=?, mr_state=?, queue_wait_started_at=?,
			    version=version+1, updated_at=?
			WHERE id=?`,
			string(nextState), in.WaitReason, in.BlockReason, string(nextMRState), nullable(waitStarted), nowStr, item.ID,
		)
		return err

	case domain.RevisionDeliveryStateSucceeded:
		return applySucceededIntentOutcomeTx(ctx, tx, item, intent, in, mrID, mrIID, mrURL, nowStr)
	}
	return domain.Invalid("unsupported merge train intent state")
}

func applySucceededIntentOutcomeTx(
	ctx context.Context,
	tx *sql.Tx,
	item domain.MergeTrainItem,
	intent domain.MergeTrainIntent,
	in FinishMergeTrainIntentInput,
	mrID, mrIID, mrURL, nowStr string,
) error {
	switch intent.Action {
	case domain.MergeTrainIntentPublishBranch:
		if verified, err := isMergeTrainCandidateVerifiedTx(ctx, tx, item); err != nil {
			return err
		} else if !verified {
			nextCI := ""
			if item.CIStatus != domain.MergeTrainCINone {
				nextCI = string(domain.MergeTrainCIStale)
			}
			_, err := tx.ExecContext(ctx, `UPDATE merge_train_items
				SET state='queued', wait_reason='', block_reason='',
				    stale_reason=CASE WHEN stale_reason=? THEN stale_reason ELSE ? END,
				    checks_passed=0, checks_summary='', review_passed=0, review_ref='',
				    epic_check_passed=0, epic_check_summary='', epic_review_passed=0, epic_review_ref='',
				    ci_status=?, ci_base_revision='', ci_head_revision='', ci_summary='', ci_started_at=NULL,
				    queue_wait_started_at=?, version=version+1, updated_at=?
				WHERE id=?`,
				domain.MergeTrainReasonMRReopened, domain.MergeTrainReasonCriteriaChanged, nextCI, nowStr, nowStr, item.ID,
			)
			return err
		}
		nextState := in.NextItemState
		if nextState == "" {
			nextState = domain.MergeTrainStatePublishing
		}
		waitStarted := ""
		if nextState == domain.MergeTrainStateQueued {
			waitStarted = nowStr
		}
		_, err := tx.ExecContext(ctx, `UPDATE merge_train_items
			SET state=?, wait_reason=?, block_reason='', queue_wait_started_at=?, version=version+1, updated_at=?
			WHERE id=?`,
			string(nextState), in.WaitReason, nullable(waitStarted), nowStr, item.ID,
		)
		return err
	case domain.MergeTrainIntentUpsertMR:
		return applySucceededUpsertMRIntentTx(ctx, tx, item, intent, in, mrID, mrIID, mrURL, nowStr)
	case domain.MergeTrainIntentMergeMR:
		if verified, err := isMergeTrainCandidateVerifiedTx(ctx, tx, item); err != nil {
			return err
		} else if !verified {
			_, err := tx.ExecContext(ctx, `UPDATE merge_train_items
				SET state='needs_decision', wait_reason='', block_reason=?,
				    mr_id=?, mr_iid=?, mr_url=?, mr_state='merged',
				    merged_revision=?,
				    ci_started_at=NULL, queue_wait_started_at=NULL,
				    version=version+1, updated_at=?
				WHERE id=?`,
				domain.MergeTrainReasonMRHeadMismatch,
				mrID, mrIID, mrURL, in.MergedRevision,
				nowStr, item.ID,
			)
			return err
		}
		return markMergeTrainItemMergedTx(ctx, tx, item, in.MergedRevision, 0, nowStr)
	default:
		return domain.Invalid("unsupported merge train intent action")
	}
}

func applySucceededUpsertMRIntentTx(
	ctx context.Context,
	tx *sql.Tx,
	item domain.MergeTrainItem,
	intent domain.MergeTrainIntent,
	in FinishMergeTrainIntentInput,
	mrID, mrIID, mrURL, nowStr string,
) error {
	if strings.TrimSpace(mrID) == "" {
		return domain.Invalid("successful upsert_mr requires non-empty mr_id")
	}
	if in.MergedRevision != "" {
		if verified, err := isMergeTrainCandidateVerifiedTx(ctx, tx, item); err != nil {
			return err
		} else if !verified {
			_, err := tx.ExecContext(ctx, `UPDATE merge_train_items
				SET state='needs_decision', wait_reason='', block_reason=?,
				    mr_id=?, mr_iid=?, mr_url=?, mr_state='merged',
				    mr_base_revision=?, mr_head_revision=?,
				    ci_started_at=NULL, queue_wait_started_at=NULL,
				    version=version+1, updated_at=?
				WHERE id=?`,
				domain.MergeTrainReasonMRHeadMismatch,
				mrID, mrIID, mrURL, intent.ExpectedBaseRevision, intent.ExpectedHeadRevision,
				nowStr, item.ID,
			)
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE merge_train_items
			SET mr_id=?, mr_iid=?, mr_url=?, mr_state='merged',
			    mr_base_revision=?, mr_head_revision=?
			WHERE id=?`,
			mrID, mrIID, mrURL, intent.ExpectedBaseRevision, intent.ExpectedHeadRevision, item.ID,
		); err != nil {
			return err
		}
		item.MRID = mrID
		return markMergeTrainItemMergedTx(ctx, tx, item, in.MergedRevision, 0, nowStr)
	}
	if verified, err := isMergeTrainCandidateVerifiedTx(ctx, tx, item); err != nil {
		return err
	} else if !verified {
		_, err := tx.ExecContext(ctx, `UPDATE merge_train_items
			SET state='queued', wait_reason='', block_reason='', stale_reason=?,
			    mr_id=?, mr_iid=?, mr_url=?, mr_state='open',
			    mr_base_revision=?, mr_head_revision=?,
			    checks_passed=0, checks_summary='', review_passed=0, review_ref='',
			    epic_check_passed=0, epic_check_summary='', epic_review_passed=0, epic_review_ref='',
			    ci_status='stale', ci_base_revision='', ci_head_revision='', ci_summary='', ci_started_at=NULL,
			    queue_wait_started_at=?, version=version+1, updated_at=?
			WHERE id=?`,
			domain.MergeTrainReasonCriteriaChanged,
			mrID, mrIID, mrURL,
			intent.ExpectedBaseRevision, intent.ExpectedHeadRevision,
			nowStr, nowStr, item.ID,
		)
		return err
	}
	nextState := in.NextItemState
	if nextState == "" {
		nextState = domain.MergeTrainStateMROpenCIPending
	}
	ciStarted := ""
	if nextState == domain.MergeTrainStateMROpenCIPending {
		ciStarted = nowStr
	}
	_, err := tx.ExecContext(ctx, `UPDATE merge_train_items
		SET state=?, wait_reason=?, block_reason='', stale_reason='',
		    mr_id=?, mr_iid=?, mr_url=?, mr_state='open',
		    mr_base_revision=?, mr_head_revision=?,
		    ci_status='pending', ci_base_revision=?, ci_head_revision=?, ci_summary='',
		    ci_started_at=?, version=version+1, updated_at=?
		WHERE id=?`,
		string(nextState), in.WaitReason,
		mrID, mrIID, mrURL,
		intent.ExpectedBaseRevision, intent.ExpectedHeadRevision,
		intent.ExpectedBaseRevision, intent.ExpectedHeadRevision,
		nullable(ciStarted), nowStr, item.ID,
	)
	return err
}

func validNonZeroRevision(rev string) bool {
	if !validRevision(rev) {
		return false
	}
	for i := range len(rev) {
		if rev[i] != '0' {
			return true
		}
	}
	return false
}

func validMergedRevisionForItem(item domain.MergeTrainItem, mergedRev string) bool {
	if !validNonZeroRevision(mergedRev) {
		return false
	}
	if item.BaseRevision != "" && mergedRev == item.BaseRevision {
		return false
	}
	for _, ref := range []string{item.AssembledRevision, item.BaseRevision, item.SourceRequestRevision} {
		if len(ref) == 40 || len(ref) == 64 {
			return len(mergedRev) == len(ref)
		}
	}
	return true
}

func markMergeTrainItemMergedTx(ctx context.Context, tx *sql.Tx, item domain.MergeTrainItem, mergedRevision string, addCIMS int64, nowStr string) error {
	if !validMergedRevisionForItem(item, mergedRevision) {
		return domain.Invalid("canonical merged_revision matching candidate object format required")
	}
	if _, err := tx.ExecContext(ctx, `UPDATE merge_train_items
		SET state='merged', wait_reason='', block_reason='', stale_reason='',
		    mr_state=CASE WHEN mr_id!='' THEN 'merged' ELSE mr_state END,
		    merged_revision=?, merged_at=?, ci_ms=ci_ms+?, ci_started_at=NULL, queue_wait_started_at=NULL,
		    version=version+1, updated_at=?
		WHERE id=?`,
		mergedRevision, nowStr, max(0, addCIMS), nowStr, item.ID,
	); err != nil {
		return err
	}
	// Sync flow_unit when boundary == target_branch and matches item.TargetBranch.
	if err := syncFlowUnitOnMergeTrainMergedTx(ctx, tx, item, mergedRevision, nowStr); err != nil {
		return err
	}
	// If this merge makes a sibling the sole remaining non-merged unit in the
	// delivery group, promote/requeue it for mandatory final-plan verification.
	if err := reconcileGroupFinalCandidateTx(ctx, tx, item.DeliveryGroupID, nowStr); err != nil {
		return err
	}
	// Promote any waiting_dependency items in the same queue whose deps are now all merged.
	return refreshQueueItemStatesTx(ctx, tx, item.RepoQueueKey, item.TargetBranch, nowStr)
}

func reconcileGroupFinalCandidateTx(ctx context.Context, tx *sql.Tx, deliveryGroupID, nowStr string) error {
	if deliveryGroupID == "" {
		return nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT id, coalesce(delivery_unit_id,''), state, epic_check_required, ci_status
		FROM merge_train_items
		WHERE delivery_group_id=?
		ORDER BY seq ASC`, deliveryGroupID,
	)
	if err != nil {
		return err
	}
	type unitSnap struct {
		id, state, ciStatus string
		epicReq             bool
	}
	latestByUnit := make(map[string]unitSnap)
	for rows.Next() {
		var id, unitID, st, ci string
		var epicReq int
		if err := rows.Scan(&id, &unitID, &st, &epicReq, &ci); err != nil {
			_ = rows.Close()
			return err
		}
		if unitID == "" {
			if st == string(domain.MergeTrainStateCancelled) {
				continue
			}
			unitID = "item:" + id
		}
		latestByUnit[unitID] = unitSnap{id: id, state: st, ciStatus: ci, epicReq: epicReq == 1}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	_ = rows.Close()

	var remaining []unitSnap
	for _, u := range latestByUnit {
		if u.state == string(domain.MergeTrainStateMerged) {
			continue
		}
		remaining = append(remaining, u)
	}
	if len(remaining) != 1 || remaining[0].epicReq || remaining[0].state == string(domain.MergeTrainStateCancelled) {
		return nil
	}
	lone := remaining[0]
	switch domain.MergeTrainItemState(lone.state) {
	case domain.MergeTrainStateAssembling, domain.MergeTrainStateVerifying:
		nextCI := ""
		if lone.ciStatus != "" {
			nextCI = string(domain.MergeTrainCIStale)
		}
		_, err := tx.ExecContext(ctx, `UPDATE merge_train_items
			SET epic_check_required=1, candidate_gen=candidate_gen+1, state='queued', wait_reason='', block_reason='',
			    stale_reason=CASE WHEN stale_reason=? THEN stale_reason ELSE ? END,
			    checks_passed=0, checks_summary='', review_passed=0, review_ref='',
			    epic_check_passed=0, epic_check_summary='', epic_review_passed=0, epic_review_ref='',
			    ci_status=?, ci_base_revision='', ci_head_revision='', ci_summary='', ci_started_at=NULL,
			    queue_wait_started_at=?, version=version+1, updated_at=?
			WHERE id=?`,
			domain.MergeTrainReasonMRReopened, domain.MergeTrainReasonCriteriaChanged, nextCI, nowStr, nowStr, lone.id,
		)
		return err
	case domain.MergeTrainStateMROpenCIPending, domain.MergeTrainStateAwaitingManualMerge, domain.MergeTrainStatePublishing:
		nextCI := ""
		if lone.ciStatus != "" {
			nextCI = string(domain.MergeTrainCIStale)
		}
		_, err := tx.ExecContext(ctx, `UPDATE merge_train_items
			SET epic_check_required=1, state='queued', wait_reason='', block_reason='',
			    stale_reason=CASE WHEN stale_reason=? THEN stale_reason ELSE ? END,
			    checks_passed=0, checks_summary='', review_passed=0, review_ref='',
			    epic_check_passed=0, epic_check_summary='', epic_review_passed=0, epic_review_ref='',
			    ci_status=?, ci_base_revision='', ci_head_revision='', ci_summary='', ci_started_at=NULL,
			    queue_wait_started_at=?, version=version+1, updated_at=?
			WHERE id=?`,
			domain.MergeTrainReasonMRReopened, domain.MergeTrainReasonCriteriaChanged, nextCI, nowStr, nowStr, lone.id,
		)
		return err
	default:
		_, err := tx.ExecContext(ctx, `UPDATE merge_train_items
			SET epic_check_required=1, version=version+1, updated_at=?
			WHERE id=?`,
			nowStr, lone.id,
		)
		return err
	}
}

func syncFlowUnitOnMergeTrainMergedTx(ctx context.Context, tx *sql.Tx, item domain.MergeTrainItem, mergedRevision, nowStr string) error {
	_, _, contrib, err := resolveMergeTrainContinuationRangeTx(ctx, tx, item.ID, item.CurrentRequestID)
	if err != nil {
		return err
	}
	seenUnits := make(map[string]bool, len(contrib))
	for _, reqID := range contrib {
		var unitID string
		err := tx.QueryRowContext(ctx, "SELECT unit_id FROM flow_attempts WHERE request_id=?", reqID).Scan(&unitID)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		if seenUnits[unitID] {
			continue
		}
		seenUnits[unitID] = true
		unit, found, err := loadFlowUnitTx(ctx, tx, unitID)
		if err != nil {
			return err
		}
		if !found ||
			unit.Outcome != domain.FlowOutcomeOpen ||
			unit.CurrentRequestID != reqID ||
			unit.Boundary != domain.FlowBoundaryTargetBranch ||
			unit.TargetBranch != item.TargetBranch {
			continue
		}
		sourceRev := resolveFlowContributorSourceRevisionTx(ctx, tx, item, reqID, mergedRevision)
		if _, err := tx.ExecContext(ctx, `UPDATE flow_units
			SET outcome='delivered', delivery_source='owner_confirm_done',
			    delivered_at=?, delivered_recorded_at=?, delivered_request_id=?,
			    delivered_revision=?, delivered_target_branch=?, delivered_target_revision=?,
			    updated_at=?
			WHERE id=? AND outcome='' AND current_request_id=?`,
			nowStr, nowStr, reqID,
			sourceRev, item.TargetBranch, mergedRevision,
			nowStr, unit.ID, reqID,
		); err != nil {
			return err
		}
	}
	return nil
}

func resolveFlowContributorSourceRevisionTx(ctx context.Context, tx *sql.Tx, item domain.MergeTrainItem, reqID, mergedRevision string) string {
	if req, err := loadWorkRequestTx(ctx, tx, reqID); err == nil && req.Result != nil && validRevision(req.Result.Revision) {
		return req.Result.Revision
	}
	if reqID == item.CurrentRequestID && validRevision(item.SourceRequestRevision) {
		return item.SourceRequestRevision
	}
	if validRevision(item.AssembledRevision) {
		return item.AssembledRevision
	}
	return mergedRevision
}

// MergeTrainPlanRequestContext identifies one work request (original member,
// intermediate continuation contributor, or current fix) contributing to a
// merge-train item.
type MergeTrainPlanRequestContext struct {
	RequestID string
	Goal      string
}

// MergeTrainPlanTaskContext identifies one confirmed merged task belonging to
// the same delivery-group plan for cross-task final interaction review.
type MergeTrainPlanTaskContext struct {
	ItemID           string
	InitialRequestID string
	RequestID        string
	Goal             string
	Requests         []MergeTrainPlanRequestContext
	MergedRevision   string
}

// MergeTrainPlanReviewContext carries the approved plan goal, current task
// goal(s) (original member + continuation/fix contributors), and confirmed
// merged task revisions for trusted final revmux review.
type MergeTrainPlanReviewContext struct {
	PlanGoal        string
	CurrentGoal     string
	CurrentRequests []MergeTrainPlanRequestContext
	MergedTasks     []MergeTrainPlanTaskContext
}

func loadMergeTrainItemRequestContextsTx(ctx context.Context, tx *sql.Tx, itemID, initialReqID, currentReqID string) ([]MergeTrainPlanRequestContext, error) {
	_, _, contrib, err := resolveMergeTrainContinuationRangeTx(ctx, tx, itemID, currentReqID)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]bool, len(contrib)+2)
	orderedIDs := make([]string, 0, len(contrib)+2)
	addID := func(id string) {
		if id == "" || seen[id] {
			return
		}
		seen[id] = true
		orderedIDs = append(orderedIDs, id)
	}
	addID(initialReqID)
	for i := len(contrib) - 1; i >= 0; i-- {
		addID(contrib[i])
	}
	addID(currentReqID)
	out := make([]MergeTrainPlanRequestContext, 0, len(orderedIDs))
	for _, rid := range orderedIDs {
		req, err := loadWorkRequestTx(ctx, tx, rid)
		if err != nil {
			return nil, err
		}
		out = append(out, MergeTrainPlanRequestContext{
			RequestID: rid,
			Goal:      strings.TrimSpace(req.Goal),
		})
	}
	return out, nil
}

// MergeTrainPlanReviewContext loads the approved group goal (when grouped),
// current request goal(s) including original member and continuation fixes,
// and all confirmed merged sibling tasks in the group.
func (s *Store) MergeTrainPlanReviewContext(ctx context.Context, itemID string) (MergeTrainPlanReviewContext, error) {
	if !observerUUID(itemID) {
		return MergeTrainPlanReviewContext{}, domain.Invalid("canonical merge train item UUID required")
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return MergeTrainPlanReviewContext{}, err
	}
	defer func() { _ = tx.Rollback() }()
	raw, err := loadRawMergeTrainItemTx(ctx, tx, itemID)
	if err != nil {
		return MergeTrainPlanReviewContext{}, err
	}
	curReqs, err := loadMergeTrainItemRequestContextsTx(ctx, tx, raw.ID, raw.InitialRequestID, raw.CurrentRequestID)
	if err != nil {
		return MergeTrainPlanReviewContext{}, err
	}
	out := MergeTrainPlanReviewContext{
		CurrentRequests: curReqs,
	}
	if len(curReqs) > 0 {
		out.CurrentGoal = curReqs[len(curReqs)-1].Goal
	}
	if raw.DeliveryGroupID != "" {
		var groupGoal string
		if err := tx.QueryRowContext(ctx, "SELECT coalesce(goal,'') FROM delivery_groups WHERE id=?", raw.DeliveryGroupID).Scan(&groupGoal); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return MergeTrainPlanReviewContext{}, domain.Conflict("delivery group plan context not found")
			}
			return MergeTrainPlanReviewContext{}, err
		}
		out.PlanGoal = strings.TrimSpace(groupGoal)
		rows, err := tx.QueryContext(ctx, `SELECT id, initial_request_id, current_request_id, merged_revision
			FROM merge_train_items
			WHERE delivery_group_id=? AND id!=? AND state='merged'
			ORDER BY seq ASC`,
			raw.DeliveryGroupID, raw.ID,
		)
		if err != nil {
			return MergeTrainPlanReviewContext{}, err
		}
		type mergedRow struct {
			id, initialReqID, reqID, mergedRev string
		}
		var mergedRows []mergedRow
		for rows.Next() {
			var r mergedRow
			if err := rows.Scan(&r.id, &r.initialReqID, &r.reqID, &r.mergedRev); err != nil {
				_ = rows.Close()
				return MergeTrainPlanReviewContext{}, err
			}
			mergedRows = append(mergedRows, r)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return MergeTrainPlanReviewContext{}, err
		}
		_ = rows.Close()
		for _, mr := range mergedRows {
			sibReqs, err := loadMergeTrainItemRequestContextsTx(ctx, tx, mr.id, mr.initialReqID, mr.reqID)
			if err != nil {
				return MergeTrainPlanReviewContext{}, err
			}
			sibGoal := ""
			if len(sibReqs) > 0 {
				sibGoal = sibReqs[len(sibReqs)-1].Goal
			}
			out.MergedTasks = append(out.MergedTasks, MergeTrainPlanTaskContext{
				ItemID:           mr.id,
				InitialRequestID: mr.initialReqID,
				RequestID:        mr.reqID,
				Goal:             sibGoal,
				Requests:         sibReqs,
				MergedRevision:   mr.mergedRev,
			})
		}
	}
	return out, tx.Commit()
}

// RecoverStrandedPublishingMergeTrainItem atomically transitions a publishing
// item after an error without ever losing an exact succeeded publish_branch
// receipt for (candidateGen, base_revision, assembled_revision).
//   - If forbiddenWaitReason != "", moves publishing/awaiting_manual_merge items
//     into awaiting_manual_merge, upgrading wait_reason to create_mr_permission_missing
//     when a succeeded publish_branch receipt already exists.
//   - If forbiddenWaitReason == "", acts only on state='publishing' with no open
//     or unknown intents: preserves published candidates in awaiting_manual_merge
//     with create_mr_permission_missing, and requeues unpublished candidates.
func (s *Store) RecoverStrandedPublishingMergeTrainItem(ctx context.Context, itemID string, candidateGen int64, forbiddenWaitReason string) error {
	if !observerUUID(itemID) {
		return domain.Invalid("canonical merge train item UUID required")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	raw, err := loadRawMergeTrainItemTx(ctx, tx, itemID)
	if err != nil {
		return err
	}
	if candidateGen > 0 && raw.CandidateGen != candidateGen {
		return tx.Commit()
	}
	var openIntents int
	if err := tx.QueryRowContext(ctx,
		"SELECT count(*) FROM merge_train_intents WHERE item_id=? AND state IN ('in_progress','unknown')",
		itemID,
	).Scan(&openIntents); err != nil {
		return err
	}
	if openIntents > 0 {
		return tx.Commit()
	}
	var publishedCount int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM merge_train_intents
		WHERE item_id=? AND action='publish_branch' AND state='succeeded'
		  AND candidate_gen=? AND expected_base_revision=? AND expected_head_revision=?`,
		itemID, raw.CandidateGen, raw.BaseRevision, raw.AssembledRevision,
	).Scan(&publishedCount); err != nil {
		return err
	}
	hasPublishReceipt := publishedCount > 0
	nowStr := s.acpNow().Format(time.RFC3339Nano)
	if err := transitionStrandedPublishingItemTx(ctx, tx, raw, hasPublishReceipt, forbiddenWaitReason, nowStr); err != nil {
		return err
	}
	return tx.Commit()
}

func transitionStrandedPublishingItemTx(
	ctx context.Context,
	tx *sql.Tx,
	raw domain.MergeTrainItem,
	hasPublishReceipt bool,
	forbiddenWaitReason, nowStr string,
) error {
	if forbiddenWaitReason != "" {
		if raw.State != domain.MergeTrainStatePublishing && raw.State != domain.MergeTrainStateAwaitingManualMerge {
			return nil
		}
		waitReason := forbiddenWaitReason
		if hasPublishReceipt {
			waitReason = domain.MergeTrainReasonCreateMRPermissionMiss
		}
		_, err := tx.ExecContext(ctx, `UPDATE merge_train_items
			SET state='awaiting_manual_merge', wait_reason=?, block_reason='',
			    queue_wait_started_at=NULL, version=version+1, updated_at=?
			WHERE id=? AND version=?`,
			waitReason, nowStr, raw.ID, raw.Version,
		)
		return err
	}
	if raw.State != domain.MergeTrainStatePublishing {
		return nil
	}
	waitReason := ""
	if hasPublishReceipt {
		waitReason = domain.MergeTrainReasonCreateMRPermissionMiss
	} else {
		verified, err := isMergeTrainCandidateVerifiedTx(ctx, tx, raw)
		if err != nil {
			return err
		}
		if verified {
			waitReason = domain.MergeTrainReasonPublishPermissionMissing
		}
	}
	if waitReason != "" {
		_, err := tx.ExecContext(ctx, `UPDATE merge_train_items
			SET state='awaiting_manual_merge', wait_reason=?, block_reason='',
			    queue_wait_started_at=NULL, version=version+1, updated_at=?
			WHERE id=? AND version=?`,
			waitReason, nowStr, raw.ID, raw.Version,
		)
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE merge_train_items
		SET state='queued', wait_reason='', block_reason='',
		    queue_wait_started_at=?, version=version+1, updated_at=?
		WHERE id=? AND version=?`,
		nowStr, nowStr, raw.ID, raw.Version,
	)
	return err
}

// FenceOrphanedInProgressMergeTrainIntentByID transitions a single still-open
// in_progress intent to state='unknown' and moves its item to reconcile_required
// after a failed post-I/O finish persistence attempt.
func (s *Store) FenceOrphanedInProgressMergeTrainIntentByID(ctx context.Context, intentID, unknownReason string) error {
	if !observerUUID(intentID) {
		return domain.Invalid("canonical intent UUID required")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	intent, err := loadMergeTrainIntentByIDTx(ctx, tx, intentID)
	if err != nil {
		return err
	}
	if intent.State != domain.RevisionDeliveryStateInProgress {
		return tx.Commit()
	}
	nowStr := s.acpNow().Format(time.RFC3339Nano)
	if err := fenceSingleInProgressIntentTx(ctx, tx, intent.ID, intent.ItemID, string(intent.Action), unknownReason, nowStr); err != nil {
		return err
	}
	return tx.Commit()
}

// RecoverOrphanedMergeTrainQueue recovers any orphaned active state on
// (repoQueueKey, targetBranch) after a transient storage error:
//   - fences any leftover in_progress external intents to unknown / reconcile_required
//   - interrupts orphaned running attempts on this queue
//   - moves stranded publishing items that already have a succeeded publish_branch
//     receipt for the current candidate/revisions to awaiting_manual_merge with
//     create_mr_permission_missing (preserving the receipt)
//   - requeues remaining stranded active items (assembling/verifying/publishing/merging)
//     that have no open or unknown intents.
//
// Callers must hold the queue mutex so no live assembly/verification/target I/O
// is executing on this queue.
func (s *Store) RecoverOrphanedMergeTrainQueue(ctx context.Context, repoQueueKey, targetBranch string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	nowStr := s.acpNow().Format(time.RFC3339Nano)
	if err := recoverMergeTrainScopeTx(ctx, tx, repoQueueKey, targetBranch, "intent_finish_persist_failed", nowStr); err != nil {
		return err
	}
	return tx.Commit()
}

// FenceOrphanedInProgressMergeTrainIntents fences any leftover in_progress
// intents and recovers stranded active items on (repoQueueKey, targetBranch).
// Callers must hold the queue mutex so no live target I/O is executing on this queue.
func (s *Store) FenceOrphanedInProgressMergeTrainIntents(ctx context.Context, repoQueueKey, targetBranch string) error {
	return s.RecoverOrphanedMergeTrainQueue(ctx, repoQueueKey, targetBranch)
}

func fenceSingleInProgressIntentTx(ctx context.Context, tx *sql.Tx, intentID, itemID, action, unknownReason, nowStr string) error {
	if unknownReason == "" {
		unknownReason = "intent_finish_persist_failed"
	}
	if _, err := tx.ExecContext(ctx, `UPDATE merge_train_intents
		SET state='unknown', unknown_reason=?, finished_at=?, version=version+1
		WHERE id=? AND state='in_progress'`,
		unknownReason, nowStr, intentID,
	); err != nil {
		return err
	}
	blockReason := domain.MergeTrainReasonUnknownPublishOutcome
	switch domain.MergeTrainIntentAction(action) {
	case domain.MergeTrainIntentUpsertMR:
		blockReason = domain.MergeTrainReasonUnknownMROutcome
	case domain.MergeTrainIntentMergeMR:
		blockReason = domain.MergeTrainReasonUnknownMergeOutcome
	}
	_, err := tx.ExecContext(ctx, `UPDATE merge_train_items
		SET state='reconcile_required', wait_reason='', block_reason=?,
		    version=version+1, updated_at=?
		WHERE id=?`,
		blockReason, nowStr, itemID,
	)
	return err
}

func recoverStrandedPublishingRowsTx(ctx context.Context, tx *sql.Tx, repoQueueKey, targetBranch, nowStr string) error {
	var (
		rows *sql.Rows
		err  error
	)
	if repoQueueKey != "" {
		rows, err = tx.QueryContext(ctx, `SELECT id FROM merge_train_items
			WHERE repo_queue_key=? AND target_branch=? AND state='publishing'
			  AND NOT EXISTS (SELECT 1 FROM merge_train_intents i WHERE i.item_id=merge_train_items.id AND i.state IN ('in_progress','unknown'))`,
			repoQueueKey, targetBranch,
		)
	} else {
		rows, err = tx.QueryContext(ctx, `SELECT id FROM merge_train_items
			WHERE state='publishing'
			  AND NOT EXISTS (SELECT 1 FROM merge_train_intents i WHERE i.item_id=merge_train_items.id AND i.state IN ('in_progress','unknown'))`)
	}
	if err != nil {
		return err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	_ = rows.Close()

	for _, id := range ids {
		raw, err := loadRawMergeTrainItemTx(ctx, tx, id)
		if err != nil {
			return err
		}
		pubOK, err := hasSucceededPublishIntentTx(ctx, tx, raw.ID, raw.CandidateGen, raw.BaseRevision, raw.AssembledRevision)
		if err != nil {
			return err
		}
		waitReason := ""
		if pubOK {
			waitReason = domain.MergeTrainReasonCreateMRPermissionMiss
		} else {
			verified, vErr := isMergeTrainCandidateVerifiedTx(ctx, tx, raw)
			if vErr != nil {
				return vErr
			}
			if verified {
				waitReason = domain.MergeTrainReasonPublishPermissionMissing
			}
		}
		if waitReason != "" {
			if _, err := tx.ExecContext(ctx, `UPDATE merge_train_items
				SET state='awaiting_manual_merge', wait_reason=?, block_reason='',
				    queue_wait_started_at=NULL, version=version+1, updated_at=?
				WHERE id=? AND version=?`,
				waitReason, nowStr, raw.ID, raw.Version,
			); err != nil {
				return err
			}
		}
	}
	return nil
}

func recoverMergeTrainScopeTx(ctx context.Context, tx *sql.Tx, repoQueueKey, targetBranch, unknownReason, nowStr string) error {
	scoped := repoQueueKey != ""
	var (
		rows *sql.Rows
		err  error
	)
	if scoped {
		rows, err = tx.QueryContext(ctx, `SELECT i.id, i.item_id, i.action
			FROM merge_train_intents i
			JOIN merge_train_items m ON m.id=i.item_id
			WHERE m.repo_queue_key=? AND m.target_branch=? AND i.state='in_progress'`,
			repoQueueKey, targetBranch,
		)
	} else {
		rows, err = tx.QueryContext(ctx, "SELECT id, item_id, action FROM merge_train_intents WHERE state='in_progress'")
	}
	if err != nil {
		return err
	}
	type openRow struct {
		intentID, itemID, action string
	}
	var openIntents []openRow
	for rows.Next() {
		var r openRow
		if err := rows.Scan(&r.intentID, &r.itemID, &r.action); err != nil {
			_ = rows.Close()
			return err
		}
		openIntents = append(openIntents, r)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	_ = rows.Close()

	for _, oi := range openIntents {
		if err := fenceSingleInProgressIntentTx(ctx, tx, oi.intentID, oi.itemID, oi.action, unknownReason, nowStr); err != nil {
			return err
		}
	}

	if scoped {
		if _, err := tx.ExecContext(ctx, `UPDATE merge_train_attempts
			SET outcome='interrupted', finished_at=?
			WHERE outcome='running'
			  AND item_id IN (SELECT id FROM merge_train_items WHERE repo_queue_key=? AND target_branch=?)`,
			nowStr, repoQueueKey, targetBranch,
		); err != nil {
			return err
		}
		if err := recoverStrandedPublishingRowsTx(ctx, tx, repoQueueKey, targetBranch, nowStr); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE merge_train_items
			SET state='queued', wait_reason='', queue_wait_started_at=?, version=version+1, updated_at=?
			WHERE repo_queue_key=? AND target_branch=?
			  AND state IN ('assembling','verifying','publishing','merging')
			  AND NOT EXISTS (SELECT 1 FROM merge_train_intents i WHERE i.item_id=merge_train_items.id AND i.state IN ('in_progress','unknown'))`,
			nowStr, nowStr, repoQueueKey, targetBranch,
		)
		return err
	}

	// Unscoped startup recovery across all queues.
	if _, err := tx.ExecContext(ctx, `UPDATE merge_train_attempts
		SET outcome='interrupted', finished_at=?
		WHERE outcome='running'`, nowStr,
	); err != nil {
		return err
	}
	if err := recoverStrandedPublishingRowsTx(ctx, tx, "", "", nowStr); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE merge_train_items
		SET state='queued', wait_reason='', queue_wait_started_at=?, version=version+1, updated_at=?
		WHERE state IN ('assembling','verifying','publishing','merging')
		  AND NOT EXISTS (SELECT 1 FROM merge_train_intents i WHERE i.item_id=merge_train_items.id AND i.state IN ('in_progress','unknown'))`,
		nowStr, nowStr,
	)
	return err
}

// RecoverMergeTrain runs during daemon startup under RecoverACP. Any external
// intent that was in_progress when the process exited is fenced in state=unknown
// (never retried blindly); active local assembly/verification without an open
// external intent is safely returned to queued with the attempt marked interrupted.
func (s *Store) RecoverMergeTrain(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	hasMT, err := hasTable(ctx, tx, "merge_train_items")
	if err != nil || !hasMT {
		return err
	}
	nowStr := s.acpNow().Format(time.RFC3339Nano)
	if err := recoverMergeTrainScopeTx(ctx, tx, "", "", domain.RevisionDeliveryUnknownDaemonRestart, nowStr); err != nil {
		return err
	}
	return tx.Commit()
}

// SaveMergeTrainRefIntent / ClearMergeTrainRefIntent / MergeTrainRefIntent
// persist local artel/mr/<id> ref publication intents for crash recovery.
func (s *Store) SaveMergeTrainRefIntent(ctx context.Context, in MergeTrainRefIntent) error {
	nowStr := s.acpNow().Format(time.RFC3339Nano)
	_, err := s.db.ExecContext(ctx, `INSERT INTO merge_train_ref_intents(
		item_id,delivery_branch,operation,previous_revision,target_revision,updated_at
	) VALUES(?,?,?,?,?,?)
	ON CONFLICT(item_id) DO UPDATE SET
		delivery_branch=excluded.delivery_branch,
		operation=excluded.operation,
		previous_revision=excluded.previous_revision,
		target_revision=excluded.target_revision,
		updated_at=excluded.updated_at`,
		in.ItemID, in.DeliveryBranch, in.Operation, in.PreviousRevision, in.TargetRevision, nowStr,
	)
	return err
}

func (s *Store) ClearMergeTrainRefIntent(ctx context.Context, itemID string) error {
	_, err := s.db.ExecContext(ctx, "DELETE FROM merge_train_ref_intents WHERE item_id=?", itemID)
	return err
}

func (s *Store) MergeTrainRefIntent(ctx context.Context, itemID string) (MergeTrainRefIntent, bool, error) {
	var out MergeTrainRefIntent
	err := s.db.QueryRowContext(ctx,
		"SELECT item_id,delivery_branch,operation,previous_revision,target_revision,updated_at FROM merge_train_ref_intents WHERE item_id=?",
		itemID,
	).Scan(&out.ItemID, &out.DeliveryBranch, &out.Operation, &out.PreviousRevision, &out.TargetRevision, &out.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return MergeTrainRefIntent{}, false, nil
	}
	if err != nil {
		return MergeTrainRefIntent{}, false, err
	}
	return out, true, nil
}

func loadMergeTrainIntentByIDTx(ctx context.Context, tx *sql.Tx, intentID string) (domain.MergeTrainIntent, error) {
	var in domain.MergeTrainIntent
	var action string
	err := tx.QueryRowContext(ctx, `SELECT
		seq, id, item_id, project_id, action, intent_key, candidate_gen, state,
		expected_base_revision, expected_head_revision,
		mr_id, mr_iid, mr_url, external_ref, merged_revision, outcome_summary,
		unknown_reason, failure_reason, resolution, resolution_reason,
		version, started_at, coalesce(finished_at,''), coalesce(resolved_at,'')
	FROM merge_train_intents WHERE id=?`, intentID).Scan(
		&in.Seq, &in.ID, &in.ItemID, &in.ProjectID, &action, &in.IntentKey, &in.CandidateGen, &in.State,
		&in.ExpectedBaseRevision, &in.ExpectedHeadRevision,
		&in.MRID, &in.MRIID, &in.MRURL, &in.ExternalRef, &in.MergedRevision, &in.OutcomeSummary,
		&in.UnknownReason, &in.FailureReason, &in.Resolution, &in.ResolutionReason,
		&in.Version, &in.StartedAt, &in.FinishedAt, &in.ResolvedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.MergeTrainIntent{}, &domain.Error{Code: "not_found", Message: "merge train intent not found"}
	}
	if err != nil {
		return domain.MergeTrainIntent{}, err
	}
	in.Action = domain.MergeTrainIntentAction(action)
	return in, nil
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
