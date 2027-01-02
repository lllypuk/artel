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

func loadCardReviewsTx(ctx context.Context, tx *sql.Tx, requestID, cardID string) ([]domain.CardReview, error) {
	hasTbl, err := hasTable(ctx, tx, "card_reviews")
	if err != nil || !hasTbl {
		return []domain.CardReview{}, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT record FROM card_reviews
 WHERE request_id=? AND card_id=? ORDER BY round ASC`, requestID, cardID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []domain.CardReview{}
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var rv domain.CardReview
		if err := json.Unmarshal(raw, &rv); err != nil {
			return nil, err
		}
		out = append(out, rv)
	}
	return out, rows.Err()
}

func loadCardReviewByIDTx(ctx context.Context, tx *sql.Tx, requestID, cardID, reviewID string) (domain.CardReview, error) {
	rv, err := requestRecord[domain.CardReview](tx.QueryRowContext(ctx,
		`SELECT record FROM card_reviews WHERE request_id=? AND card_id=? AND id=?`,
		requestID, cardID, reviewID))
	if err == nil {
		return rv, nil
	}
	var dErr *domain.Error
	if errors.As(err, &dErr) && dErr.Code == "not_found" {
		if syn, found, sErr := loadCandidateRepeatStopAsCardReviewTx(ctx, tx, requestID, cardID, reviewID); sErr != nil {
			return domain.CardReview{}, sErr
		} else if found {
			return syn, nil
		}
	}
	return domain.CardReview{}, err
}

func hasActiveCardReviewTx(ctx context.Context, tx *sql.Tx, cardID string) (bool, error) {
	hasTbl, err := hasTable(ctx, tx, "card_reviews")
	if err != nil || !hasTbl {
		return false, err
	}
	var active bool
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(
 SELECT 1 FROM card_reviews WHERE card_id=? AND state IN ('pending','running')
)`, cardID).Scan(&active)
	return active, err
}

func hasActiveCardReviewForRequestTx(ctx context.Context, tx *sql.Tx, requestID string) (bool, error) {
	hasTbl, err := hasTable(ctx, tx, "card_reviews")
	if err != nil || !hasTbl {
		return false, err
	}
	var active bool
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(
 SELECT 1 FROM card_reviews WHERE request_id=? AND state IN ('pending','running')
)`, requestID).Scan(&active)
	return active, err
}

func countCardReviewGrantRoundsTx(ctx context.Context, tx *sql.Tx, cardID string) (int, error) {
	hasTbl, err := hasTable(ctx, tx, "card_review_grants")
	if err != nil || !hasTbl {
		return 0, err
	}
	var extra int
	if err := tx.QueryRowContext(ctx, `SELECT coalesce(sum(extra_rounds), 0) FROM card_review_grants WHERE card_id=?`, cardID).Scan(&extra); err != nil {
		return 0, err
	}
	if extra < 0 {
		return 0, nil
	}
	return extra, nil
}

func loadCardReviewGrantsTx(ctx context.Context, tx *sql.Tx, cardID string) ([]domain.CardReviewGrant, error) {
	hasTbl, err := hasTable(ctx, tx, "card_review_grants")
	if err != nil || !hasTbl {
		return []domain.CardReviewGrant{}, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT id,request_id,card_id,grant_no,extra_rounds,target_result_version,target_revision,
 expected_block_event_id,expected_review_id,reason,granted_by,review_id,granted_at
 FROM card_review_grants WHERE card_id=? ORDER BY grant_no ASC`, cardID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []domain.CardReviewGrant{}
	for rows.Next() {
		var g domain.CardReviewGrant
		if err := rows.Scan(
			&g.ID, &g.RequestID, &g.CardID, &g.GrantNo, &g.ExtraRounds,
			&g.TargetResultVersion, &g.TargetRevision, &g.ExpectedBlockEventID, &g.ExpectedReviewID,
			&g.Reason, &g.GrantedBy, &g.ReviewID, &g.GrantedAt,
		); err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

func effectiveCardReviewMaxRoundsTx(ctx context.Context, tx *sql.Tx, cardID string, baseMaxRounds int) (int, error) {
	base := normalizeReviewMaxRounds(baseMaxRounds)
	extra, err := countCardReviewGrantRoundsTx(ctx, tx, cardID)
	if err != nil {
		return 0, err
	}
	return min(base+extra, domain.MaxEffectiveReviewMaxRounds), nil
}

func countCardConsumedCandidateReviewRoundsTx(ctx context.Context, tx *sql.Tx, requestID, cardID string) (int, error) {
	hasTbl, err := hasTable(ctx, tx, "request_tech_ops")
	if err != nil || !hasTbl {
		return 0, err
	}
	var n int
	err = tx.QueryRowContext(ctx, `SELECT count(*) FROM request_tech_ops
 WHERE request_id=? AND card_id=? AND kind='candidate_review' AND budget_consumed=1`, requestID, cardID).Scan(&n)
	return n, err
}

func countCardConsumedCandidateReviewErrorRoundsTx(ctx context.Context, tx *sql.Tx, requestID, cardID string) (int, error) {
	hasTbl, err := hasTable(ctx, tx, "request_tech_ops")
	if err != nil || !hasTbl {
		return 0, err
	}
	var n int
	err = tx.QueryRowContext(ctx, `SELECT count(*) FROM request_tech_ops
 WHERE request_id=? AND card_id=? AND kind='candidate_review' AND budget_consumed=1
 AND (
  status='interrupted'
  OR (status IN ('failed','superseded') AND error_code IN ('review_error','review_synthesis_failed','review_degraded','daemon_restarted'))
 )`, requestID, cardID).Scan(&n)
	return n, err
}

func countCardUsedReviewRoundsTx(ctx context.Context, tx *sql.Tx, requestID, cardID string) (int, error) {
	var cardRevCount int
	if hasRev, err := hasTable(ctx, tx, "card_reviews"); err != nil {
		return 0, err
	} else if hasRev {
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM card_reviews WHERE request_id=? AND card_id=?`, requestID, cardID).Scan(&cardRevCount); err != nil {
			return 0, err
		}
	}
	candCount, err := countCardConsumedCandidateReviewRoundsTx(ctx, tx, requestID, cardID)
	if err != nil {
		return 0, err
	}
	return cardRevCount + candCount, nil
}

func hasFailedCardReviewForHead(history []domain.CardReview, headRev string) bool {
	for _, r := range history {
		if r.State == domain.RequestReviewFailed && r.HeadRevision == headRev {
			return true
		}
	}
	return false
}

func nextCardReviewCycle(history []domain.CardReview, currentCycle int) int {
	for _, r := range history {
		if r.Cycle == currentCycle && (r.State == domain.RequestReviewPassed ||
			r.State == domain.RequestReviewInterrupted || r.State == domain.RequestReviewError) {
			return currentCycle + 1
		}
	}
	return currentCycle
}

func resolveCardReviewCycleAndRetry(
	baseRev string,
	revision, retryOf string,
	resultVersion int64,
	history []domain.CardReview,
) (int, error) {
	if len(history) == 0 {
		if retryOf != "" {
			return 0, domain.Conflict("no prior card review to retry")
		}
		return 1, nil
	}
	if hasFailedCardReviewForHead(history, revision) {
		return 0, domain.Conflict("blocking review findings require a new revision before another card review")
	}
	latest := history[len(history)-1]
	sameHead := latest.HeadRevision == revision
	sameRange := sameHead && latest.BaseRevision == baseRev
	sameTarget := sameRange && latest.ResultVersion == resultVersion
	if sameTarget && latest.State == domain.RequestReviewPassed {
		return 0, domain.Conflict("card review already passed for current result version and revision")
	}
	if sameHead && latest.State != domain.RequestReviewPassed {
		if latest.BaseRevision != baseRev {
			return 0, domain.Conflict("explicit retry_of with matching review_scope required to retry incomplete card review")
		}
		switch latest.State {
		case domain.RequestReviewDegraded:
			if retryOf != latest.ID {
				return 0, domain.Conflict("explicit retry_of required to retry degraded card review")
			}
			return latest.Cycle, nil
		case domain.RequestReviewError, domain.RequestReviewInterrupted:
			if retryOf != latest.ID {
				return 0, domain.Conflict("explicit retry_of required to retry failed card review")
			}
			return latest.Cycle + 1, nil
		default:
			return 0, domain.Conflict("card review cannot be retried")
		}
	}
	if retryOf != "" {
		return 0, domain.Conflict("retry_of cannot be used for a different card revision")
	}
	return nextCardReviewCycle(history, latest.Cycle), nil
}

func selectCardReviewProfileAndName(cardID string, cycle int, retryOf string, history []domain.CardReview, policy ReviewPolicy) (profile, task, run string) {
	hasCompletedRound := false
	runInCycle := 1
	for _, r := range history {
		if r.State == domain.RequestReviewPassed || r.State == domain.RequestReviewFailed {
			hasCompletedRound = true
		}
		if r.Cycle == cycle {
			runInCycle++
		}
	}
	profile = policy.InitialProfile
	if hasCompletedRound {
		profile = policy.ConfirmProfile
	}
	task = "artel-card-" + cardID
	if cycle > 1 {
		task = fmt.Sprintf("artel-card-%s-c%d", cardID, cycle)
	}
	switch {
	case retryOf != "":
		run = fmt.Sprintf("%02d-retry", runInCycle)
	case cycle == 1 && runInCycle == 1:
		run = "01-initial"
	default:
		run = fmt.Sprintf("%02d-after-fix", runInCycle)
	}
	return profile, task, run
}

func resolveCardReviewBaseRevisionTx(
	ctx context.Context,
	tx *sql.Tx,
	requestID string,
	latestRes domain.CardResult,
	cardWS RequestWorkspace,
	rawScope, retryOf string,
	history []domain.CardReview,
) (scope, baseRev string, err error) {
	scope = strings.TrimSpace(rawScope)
	if !domain.ValidCardReviewScope(scope) {
		return "", "", domain.Invalid("review_scope must be task or chain")
	}
	if scope == "" {
		scope = domain.CardReviewScopeTask
	}
	taskBase := latestRes.BaseRevision
	if taskBase == "" {
		taskBase = cardWS.BaseRevision
	}
	chainBase := taskBase
	if pinned, _, found, pErr := loadRequestPinnedBaseTx(ctx, tx, requestID); pErr != nil {
		return "", "", pErr
	} else if found && validRevision(pinned) {
		chainBase = pinned
	} else if reqWS, hasReqWS, wsErr := loadRequestWorkspace(ctx, tx, requestID); wsErr != nil {
		return "", "", wsErr
	} else if hasReqWS && validRevision(reqWS.BaseRevision) {
		chainBase = reqWS.BaseRevision
	}
	desired := taskBase
	if scope == domain.CardReviewScopeChain {
		desired = chainBase
	}
	if retryOf != "" {
		for _, item := range history {
			if item.ID != retryOf {
				continue
			}
			if rawScope == "" && item.Scope != "" {
				scope = item.Scope
				desired = item.BaseRevision
			} else if item.BaseRevision != desired {
				return "", "", domain.Conflict("retry_of review_scope does not match original card review base")
			}
			break
		}
	}
	if !validRevision(desired) {
		return "", "", domain.Conflict("card review base revision unavailable")
	}
	return scope, desired, nil
}

func (t *requestTx) checkCardActiveWorkflowFencesTx(cardID string) error {
	if open, err := hasOpenCandidateCommitIntentForCardTx(t.ctx, t.tx, t.RequestID, cardID); err != nil {
		return err
	} else if open {
		return domain.Conflict("card has an open candidate commit submission pending finalization")
	}
	if activeRev, err := hasActiveCardReviewTx(t.ctx, t.tx, cardID); err != nil {
		return err
	} else if activeRev {
		return domain.Conflict("card review is already pending or running")
	}
	if activeChk, err := hasActiveCardAcceptanceChecksTx(t.ctx, t.tx, cardID); err != nil {
		return err
	} else if activeChk {
		return domain.Conflict("card acceptance checks are in progress")
	}
	if activeOp, err := hasActiveTechOpForCardTx(t.ctx, t.tx, t.RequestID, cardID); err != nil {
		return err
	} else if activeOp {
		return domain.Conflict("card has an active technical operation in progress")
	}
	var devRunning bool
	if err := t.tx.QueryRowContext(t.ctx, `SELECT EXISTS(
 SELECT 1 FROM acp_assignments WHERE request_id=? AND participant=? AND phase IN ('setup','running')
)`, t.RequestID, cardID).Scan(&devRunning); err != nil {
		return err
	}
	if devRunning {
		return domain.Conflict("card has an active developer turn in progress")
	}
	return nil
}

func (t *requestTx) validateCardReviewPreconditions(in RequestInput, c domain.RequestCard, policy ReviewPolicy) (domain.CardResult, RequestWorkspace, error) {
	if err := t.validateCardReviewInputsAndGates(in, c, policy); err != nil {
		return domain.CardResult{}, RequestWorkspace{}, err
	}
	if err := t.validateCardReviewStateFences(c.ID); err != nil {
		return domain.CardResult{}, RequestWorkspace{}, err
	}
	return t.loadVerifiedCardReviewTarget(c, in.Revision)
}

func (t *requestTx) validateCardReviewInputsAndGates(in RequestInput, c domain.RequestCard, policy ReviewPolicy) error {
	if !t.request.UsesTaskResult() {
		return domain.Conflict("per-card reviews require task_result_v1 protocol")
	}
	if t.request.State != "in_progress" {
		return domain.Conflict("request must be in progress")
	}
	required, err := t.effectiveReviewRequired()
	if err != nil {
		return err
	}
	if !required {
		return domain.Conflict("revmux review is not enabled for this request")
	}
	if !validRevision(in.Revision) || !validResultText(in.Verification, 8192, true) {
		return domain.Invalid("exact revision and verification required")
	}
	if in.RetryOf != "" && !observerUUID(in.RetryOf) {
		return domain.Invalid("canonical retry_of review UUID required")
	}
	if policy.Unavailable {
		return domain.Conflict("trusted revmux review worker is not configured for project")
	}
	if c.Spec.EffectiveDeliverableKind() != domain.DeliverableKindGit {
		return domain.Conflict("revmux card review is only applicable to git deliverable cards")
	}
	if err := t.rejectAlreadyAcceptedCardReviewTx(c); err != nil {
		return err
	}
	return nil
}

func (t *requestTx) rejectAlreadyAcceptedCardReviewTx(c domain.RequestCard) error {
	if c.State == "done" || c.State == "pull_request" {
		return domain.Conflict("card result is already accepted; request rework before requesting another review")
	}
	if st, hasSt, err := loadCardResultStateTx(t.ctx, t.tx, c.ID); err != nil {
		return err
	} else if hasSt && st.AcceptanceState == domain.CardAcceptanceStateAccepted {
		return domain.Conflict("card result is already accepted; request rework before requesting another review")
	}
	return nil
}

// hasBlockingDecisionsForCardTx reports whether any unresolved owner decision
// blocks cardID: either a global request decision (not bound to a card_reviews
// row) or a review-bound decision owned by cardID or one of its transitive
// dependencies. Review-bound decisions owned solely by independent sibling
// cards do NOT block cardID.
func hasBlockingDecisionsForCardTx(ctx context.Context, tx *sql.Tx, requestID, cardID, excludeDecisionID string) (bool, error) {
	cards, err := loadAllRequestCardsTx(ctx, tx, requestID)
	if err != nil {
		return false, err
	}
	byID := make(map[string]domain.RequestCard, len(cards))
	for _, c := range cards {
		byID[c.ID] = c
	}
	scopeCards := map[string]bool{cardID: true}
	queue := []string{cardID}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, depID := range byID[cur].DependsOn {
			if !scopeCards[depID] {
				scopeCards[depID] = true
				queue = append(queue, depID)
			}
		}
	}
	rows, err := tx.QueryContext(ctx, `SELECT d.id, coalesce(cr.card_id, '')
 FROM request_decisions d
 LEFT JOIN card_reviews cr ON cr.request_id=d.request_id AND cr.id=coalesce(json_extract(d.record,'$.review_id'),'')
 WHERE d.request_id=? AND json_extract(d.record,'$.choice')=''`, requestID)
	if err != nil {
		return false, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var decID, ownerCardID string
		if err := rows.Scan(&decID, &ownerCardID); err != nil {
			return false, err
		}
		if excludeDecisionID != "" && decID == excludeDecisionID {
			continue
		}
		if ownerCardID == "" || scopeCards[ownerCardID] {
			return true, nil
		}
	}
	return false, rows.Err()
}

func (t *requestTx) validateCardReviewStateFences(cardID string) error {
	if unresolved, err := hasBlockingDecisionsForCardTx(t.ctx, t.tx, t.RequestID, cardID, ""); err != nil {
		return err
	} else if unresolved {
		return domain.Conflict("owner decisions must be answered")
	}
	if activePause, err := loadActiveCardReviewPauseTx(t.ctx, t.tx, cardID); err != nil {
		return err
	} else if activePause != nil {
		return domain.Conflict("card review is paused; resume pause or use card review-continue with expected_pause_id")
	}
	if activeStop, err := loadActiveCardReviewRepeatStopTx(t.ctx, t.tx, cardID); err != nil {
		return err
	} else if activeStop != nil {
		return domain.Conflict("card review is stopped after repeated findings; owner must clear repeat stop before requesting review")
	}
	if err := t.checkCardActiveWorkflowFencesTx(cardID); err != nil {
		return err
	}
	var cardOrCoordBlocked bool
	if err := t.tx.QueryRowContext(t.ctx, `SELECT EXISTS(
 SELECT 1 FROM acp_assignments WHERE request_id=? AND participant IN (?, 'coordinator') AND phase='blocked'
)`, t.RequestID, cardID).Scan(&cardOrCoordBlocked); err != nil {
		return err
	}
	if cardOrCoordBlocked {
		return domain.Conflict("card is blocked pending owner recovery")
	}
	return nil
}

func (t *requestTx) loadVerifiedCardReviewTarget(c domain.RequestCard, revision string) (domain.CardResult, RequestWorkspace, error) {
	cardWS, hasWS, err := loadCardWorkspace(t.ctx, t.tx, c.ID)
	if err != nil {
		return domain.CardResult{}, RequestWorkspace{}, err
	}
	if !hasWS || cardWS.State != RequestWorkspaceReady {
		return domain.CardResult{}, RequestWorkspace{}, domain.Conflict("card workspace is not ready")
	}
	latest, hasRes, err := loadLatestCardResultTx(t.ctx, t.tx, t.RequestID, c.ID)
	if err != nil {
		return domain.CardResult{}, RequestWorkspace{}, err
	}
	if !hasRes || latest.DeliverableKind != domain.DeliverableKindGit || latest.HeadRevision != revision || c.Revision != revision {
		return domain.CardResult{}, RequestWorkspace{}, domain.Conflict("card revision must match its latest submitted candidate result")
	}
	curDeps, err := snapshotAcceptedDependencyResultsTx(t.ctx, t.tx, t.RequestID, c.DependsOn)
	if err != nil {
		return domain.CardResult{}, RequestWorkspace{}, err
	}
	if !slices.Equal(latest.Dependencies, curDeps) {
		return domain.CardResult{}, RequestWorkspace{}, domain.Conflict("card result is pinned to a stale dependency result version; resubmit against the updated dependency")
	}
	return latest, cardWS, nil
}

func (t *requestTx) validateCardReview(in RequestInput, policy ReviewPolicy) (domain.CardReview, RequestWorkspace, []string, error) {
	policy = policy.normalized()
	c, err := t.card(t.CardID)
	if err != nil {
		return domain.CardReview{}, RequestWorkspace{}, nil, err
	}
	latest, cardWS, err := t.validateCardReviewPreconditions(in, c, policy)
	if err != nil {
		return domain.CardReview{}, RequestWorkspace{}, nil, err
	}
	history, err := loadCardReviewsTx(t.ctx, t.tx, t.RequestID, c.ID)
	if err != nil {
		return domain.CardReview{}, RequestWorkspace{}, nil, err
	}
	candRounds, err := countCardConsumedCandidateReviewRoundsTx(t.ctx, t.tx, t.RequestID, c.ID)
	if err != nil {
		return domain.CardReview{}, RequestWorkspace{}, nil, err
	}
	effectiveMax, err := effectiveCardReviewMaxRoundsTx(t.ctx, t.tx, c.ID, policy.MaxRounds)
	if err != nil {
		return domain.CardReview{}, RequestWorkspace{}, nil, err
	}
	if len(history)+candRounds+1 > effectiveMax {
		return domain.CardReview{}, RequestWorkspace{}, nil, domain.Conflict("card review round limit reached")
	}
	scope, baseRev, err := resolveCardReviewBaseRevisionTx(t.ctx, t.tx, t.RequestID, latest, cardWS, in.ReviewScope, in.RetryOf, history)
	if err != nil {
		return domain.CardReview{}, RequestWorkspace{}, nil, err
	}
	cycle, err := resolveCardReviewCycleAndRetry(baseRev, in.Revision, in.RetryOf, latest.ResultVersion, history)
	if err != nil {
		return domain.CardReview{}, RequestWorkspace{}, nil, err
	}
	if stoppedHead, err := hasRepeatStopForCardHeadTx(t.ctx, t.tx, c.ID, in.Revision); err != nil {
		return domain.CardReview{}, RequestWorkspace{}, nil, err
	} else if stoppedHead {
		return domain.CardReview{}, RequestWorkspace{}, nil, domain.Conflict("blocking review findings require a new revision before another card review")
	}
	profile, task, run := selectCardReviewProfileAndName(c.ID, cycle, in.RetryOf, history, policy)
	depRevs, err := loadCardDepAcceptedGitRevsTx(t.ctx, t.tx, t.RequestID, c.DependsOn)
	if err != nil {
		return domain.CardReview{}, RequestWorkspace{}, nil, err
	}
	return domain.CardReview{
		ID:            uuid.NewV4().String(),
		RequestID:     t.RequestID,
		CardID:        c.ID,
		ResultVersion: latest.ResultVersion,
		CardVersion:   c.Version,
		Round:         len(history) + 1,
		Cycle:         cycle,
		Scope:         scope,
		RevmuxTask:    task,
		RevmuxRun:     run,
		Profile:       profile,
		State:         domain.RequestReviewPending,
		BaseRevision:  baseRev,
		HeadRevision:  in.Revision,
		Verification:  in.Verification,
		RequestedBy:   t.Actor,
		RetryOf:       in.RetryOf,
		MaxRounds:     effectiveMax,
		Findings:      []domain.RequestReviewFinding{},
		CreatedAt:     t.now,
	}, cardWS, depRevs, nil
}

func (t *requestTx) planCardRequestReviewAction(in RequestInput, projectRoot string, policy *ReviewPolicy) (RequestMutationPlan, error) {
	var p ReviewPolicy
	if policy != nil {
		p = *policy
	}
	rv, cardWS, depRevs, err := t.validateCardReview(in, p)
	if err != nil {
		return RequestMutationPlan{}, err
	}
	return RequestMutationPlan{
		NeedsWorkspaceOp:  true,
		Action:            "card-request-review",
		ProjectID:         t.request.ProjectID,
		ProjectRoot:       projectRoot,
		CardID:            rv.CardID,
		Workspace:         cardWS,
		EffectiveRevision: rv.HeadRevision,
		DepRevisions:      depRevs,
		CloseCards:        []domain.VerifiedCard{{CardID: rv.CardID, Version: rv.CardVersion, Revision: rv.HeadRevision}},
	}, nil
}

func (t *requestTx) requestCardReview(in RequestInput, guard *RequestCommitGuard) (domain.CardReview, error) {
	var policy ReviewPolicy
	if guard != nil && guard.ReviewPolicy != nil {
		policy = *guard.ReviewPolicy
	}
	rv, _, _, err := t.validateCardReview(in, policy)
	if err != nil {
		return domain.CardReview{}, err
	}
	if guard != nil && len(guard.ExpectedCloseCards) > 0 {
		exp := []domain.VerifiedCard{{CardID: rv.CardID, Version: rv.CardVersion, Revision: rv.HeadRevision}}
		if !slices.Equal(exp, guard.ExpectedCloseCards) {
			return domain.CardReview{}, domain.Conflict("card changed during revision verification")
		}
	}
	if _, err := t.tx.ExecContext(t.ctx, "UPDATE work_requests SET review_required=1 WHERE id=?", t.RequestID); err != nil {
		return domain.CardReview{}, err
	}
	recordJSON, err := json.Marshal(rv)
	if err != nil {
		return domain.CardReview{}, err
	}
	if _, err := t.tx.ExecContext(t.ctx, `INSERT INTO card_reviews(
 id,request_id,card_id,result_version,round,cycle,scope,revmux_task,revmux_run,profile,state,
 base_revision,head_revision,card_version,verification,retry_of,claim,record
) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,'',?)`,
		rv.ID, rv.RequestID, rv.CardID, rv.ResultVersion, rv.Round, rv.Cycle, rv.Scope,
		rv.RevmuxTask, rv.RevmuxRun, rv.Profile, string(rv.State),
		rv.BaseRevision, rv.HeadRevision, rv.CardVersion, rv.Verification, rv.RetryOf, string(recordJSON)); err != nil {
		return domain.CardReview{}, err
	}
	if err := supersedeCardReviewBlockSignalsTx(t.ctx, t.tx, t.RequestID, rv.CardID, t.now, domain.NotificationSupersededReviewSuperseded); err != nil {
		return domain.CardReview{}, err
	}
	return rv, nil
}

func supersedeCardReviewBlockSignalsTx(ctx context.Context, tx *sql.Tx, requestID, cardID, now, reason string) error {
	if err := supersedeCardReviewNotificationsTx(ctx, tx, requestID, cardID, now, reason); err != nil {
		return err
	}
	if err := supersedeCardReviewCallbacksTx(ctx, tx, requestID, cardID, now, reason); err != nil {
		return err
	}
	return supersedeCardReviewReactionsTx(ctx, tx, requestID, cardID, now, reason)
}

func supersedeCardReviewNotificationsTx(ctx context.Context, tx *sql.Tx, requestID, cardID, now, reason string) error {
	exists, err := hasTable(ctx, tx, "request_notifications")
	if err != nil || !exists {
		return err
	}
	hasStops, err := hasTable(ctx, tx, "card_review_repeat_stops")
	if err != nil {
		return err
	}
	if hasStops {
		if _, err := tx.ExecContext(ctx,
			`UPDATE request_notifications SET state='superseded', superseded_at=?, superseded_reason=?, version=version+1, updated_at=?
 WHERE request_id=? AND kind=? AND block_source=?
   AND (review_id IN (SELECT id FROM card_reviews WHERE request_id=? AND card_id=?) OR review_id IN (SELECT review_id FROM card_review_repeat_stops WHERE request_id=? AND card_id=?))
   AND state='pending'`,
			now, reason, now, requestID, domain.NotificationKindWorkBlocked, domain.RequestBlockSourceReview, requestID, cardID, requestID, cardID); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx,
			`UPDATE request_notifications SET superseded_at=?, superseded_reason=?, version=version+1, updated_at=?
 WHERE request_id=? AND kind=? AND block_source=?
   AND (review_id IN (SELECT id FROM card_reviews WHERE request_id=? AND card_id=?) OR review_id IN (SELECT review_id FROM card_review_repeat_stops WHERE request_id=? AND card_id=?))
   AND state IN ('delivering','unknown','queued') AND superseded_at IS NULL`,
			now, reason, now, requestID, domain.NotificationKindWorkBlocked, domain.RequestBlockSourceReview, requestID, cardID, requestID, cardID)
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE request_notifications SET state='superseded', superseded_at=?, superseded_reason=?, version=version+1, updated_at=?
 WHERE request_id=? AND kind=? AND block_source=?
   AND review_id IN (SELECT id FROM card_reviews WHERE request_id=? AND card_id=?)
   AND state='pending'`,
		now, reason, now, requestID, domain.NotificationKindWorkBlocked, domain.RequestBlockSourceReview, requestID, cardID); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx,
		`UPDATE request_notifications SET superseded_at=?, superseded_reason=?, version=version+1, updated_at=?
 WHERE request_id=? AND kind=? AND block_source=?
   AND review_id IN (SELECT id FROM card_reviews WHERE request_id=? AND card_id=?)
   AND state IN ('delivering','unknown','queued') AND superseded_at IS NULL`,
		now, reason, now, requestID, domain.NotificationKindWorkBlocked, domain.RequestBlockSourceReview, requestID, cardID)
	return err
}

func supersedeCardReviewCallbacksTx(ctx context.Context, tx *sql.Tx, requestID, cardID, now, reason string) error {
	exists, err := hasTable(ctx, tx, "request_callbacks")
	if err != nil || !exists {
		return err
	}
	hasStops, err := hasTable(ctx, tx, "card_review_repeat_stops")
	if err != nil {
		return err
	}
	if hasStops {
		if _, err := tx.ExecContext(ctx,
			`UPDATE request_callbacks SET state='superseded', superseded_at=?, superseded_reason=?, version=version+1, updated_at=?
 WHERE request_id=? AND kind=? AND block_source=?
   AND (review_id IN (SELECT id FROM card_reviews WHERE request_id=? AND card_id=?) OR review_id IN (SELECT review_id FROM card_review_repeat_stops WHERE request_id=? AND card_id=?))
   AND state='pending'`,
			now, reason, now, requestID, domain.CallbackKindWorkBlocked, domain.RequestBlockSourceReview, requestID, cardID, requestID, cardID); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx,
			`UPDATE request_callbacks SET superseded_at=?, superseded_reason=?, version=version+1, updated_at=?
 WHERE request_id=? AND kind=? AND block_source=?
   AND (review_id IN (SELECT id FROM card_reviews WHERE request_id=? AND card_id=?) OR review_id IN (SELECT review_id FROM card_review_repeat_stops WHERE request_id=? AND card_id=?))
   AND state IN ('dispatching','unknown','accepted','processing') AND superseded_at IS NULL`,
			now, reason, now, requestID, domain.CallbackKindWorkBlocked, domain.RequestBlockSourceReview, requestID, cardID, requestID, cardID)
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE request_callbacks SET state='superseded', superseded_at=?, superseded_reason=?, version=version+1, updated_at=?
 WHERE request_id=? AND kind=? AND block_source=?
   AND review_id IN (SELECT id FROM card_reviews WHERE request_id=? AND card_id=?)
   AND state='pending'`,
		now, reason, now, requestID, domain.CallbackKindWorkBlocked, domain.RequestBlockSourceReview, requestID, cardID); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx,
		`UPDATE request_callbacks SET superseded_at=?, superseded_reason=?, version=version+1, updated_at=?
 WHERE request_id=? AND kind=? AND block_source=?
   AND review_id IN (SELECT id FROM card_reviews WHERE request_id=? AND card_id=?)
   AND state IN ('dispatching','unknown','accepted','processing') AND superseded_at IS NULL`,
		now, reason, now, requestID, domain.CallbackKindWorkBlocked, domain.RequestBlockSourceReview, requestID, cardID)
	return err
}

func supersedeCardReviewReactionsTx(ctx context.Context, tx *sql.Tx, requestID, cardID, now, reason string) error {
	exists, err := hasTable(ctx, tx, "block_reactions")
	if err != nil || !exists {
		return err
	}
	hasStops, err := hasTable(ctx, tx, "card_review_repeat_stops")
	if err != nil {
		return err
	}
	if hasStops {
		if _, err := tx.ExecContext(ctx,
			`UPDATE block_reactions SET state='superseded', superseded_at=?, superseded_reason=?, version=version+1, updated_at=?
 WHERE request_id=? AND block_source=?
   AND (review_id IN (SELECT id FROM card_reviews WHERE request_id=? AND card_id=?) OR review_id IN (SELECT review_id FROM card_review_repeat_stops WHERE request_id=? AND card_id=?))
   AND state IN ('pending','received')`,
			now, reason, now, requestID, domain.RequestBlockSourceReview, requestID, cardID, requestID, cardID); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx,
			`UPDATE block_reactions SET superseded_at=COALESCE(superseded_at,?), superseded_reason=?, version=version+1, updated_at=?
 WHERE request_id=? AND block_source=?
   AND (review_id IN (SELECT id FROM card_reviews WHERE request_id=? AND card_id=?) OR review_id IN (SELECT review_id FROM card_review_repeat_stops WHERE request_id=? AND card_id=?))
   AND state IN ('analyzing','unknown','recommended')
   AND (superseded_at IS NULL OR superseded_reason=?)`,
			now, reason, now, requestID, domain.RequestBlockSourceReview, requestID, cardID, requestID, cardID, domain.BlockReactionSupersededBindingRevoked)
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE block_reactions SET state='superseded', superseded_at=?, superseded_reason=?, version=version+1, updated_at=?
 WHERE request_id=? AND block_source=?
   AND review_id IN (SELECT id FROM card_reviews WHERE request_id=? AND card_id=?)
   AND state IN ('pending','received')`,
		now, reason, now, requestID, domain.RequestBlockSourceReview, requestID, cardID); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx,
		`UPDATE block_reactions SET superseded_at=COALESCE(superseded_at,?), superseded_reason=?, version=version+1, updated_at=?
 WHERE request_id=? AND block_source=?
   AND review_id IN (SELECT id FROM card_reviews WHERE request_id=? AND card_id=?)
   AND state IN ('analyzing','unknown','recommended')
   AND (superseded_at IS NULL OR superseded_reason=?)`,
		now, reason, now, requestID, domain.RequestBlockSourceReview, requestID, cardID, domain.BlockReactionSupersededBindingRevoked)
	return err
}

func insertCardReviewBlockedEventTx(
	ctx context.Context,
	tx *sql.Tx,
	clients *domain.CallbackClientRegistry,
	requestID, projectID, cardID string,
	resultVersion int64,
	now, reviewID string,
	state domain.RequestReviewState,
	participant string,
) (string, error) {
	eventID := uuid.NewV4().String()
	sourceID := domain.CardReviewSourceID(cardID, reviewID)
	if err := insertRequestEventTx(ctx, tx, domain.RequestEvent{
		EventID:       eventID,
		Kind:          domain.RequestEventWorkBlocked,
		RequestID:     requestID,
		ProjectID:     projectID,
		OccurredAt:    now,
		CardID:        cardID,
		ResultVersion: resultVersion,
		BlockSource:   domain.RequestBlockSourceReview,
		Participant:   participant,
		ReviewID:      reviewID,
		ReviewState:   string(state),
	}); err != nil {
		return "", err
	}
	if err := materializeNotificationForActiveBindingTx(ctx, tx, requestID, now, notificationCandidate{
		Kind:        domain.NotificationKindWorkBlocked,
		SourceID:    sourceID,
		BlockSource: domain.RequestBlockSourceReview,
		Participant: participant,
		ReviewID:    reviewID,
		ReviewState: string(state),
		EventID:     eventID,
	}); err != nil {
		return "", err
	}
	if err := materializeCallbackForActiveBindingTx(ctx, tx, clients, requestID, now, callbackCandidate{
		Kind:        domain.CallbackKindWorkBlocked,
		SourceID:    sourceID,
		BlockSource: domain.RequestBlockSourceReview,
		Participant: participant,
		ReviewID:    reviewID,
		ReviewState: string(state),
		EventID:     eventID,
	}); err != nil {
		return "", err
	}
	if err := materializeBlockReactionsForActiveBindingsTx(ctx, tx, requestID, now, blockReactionCandidate{
		SourceID:    sourceID,
		BlockSource: domain.RequestBlockSourceReview,
		Participant: participant,
		ReviewID:    reviewID,
		ReviewState: string(state),
		EventID:     eventID,
	}); err != nil {
		return "", err
	}
	return eventID, nil
}

func blockCardReviewAssignmentTx(ctx context.Context, tx *sql.Tx, requestID, cardID string) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO acp_assignments(request_id,participant,wake,phase) VALUES(?,?,0,'blocked')
 ON CONFLICT(request_id,participant) DO UPDATE SET phase='blocked'`, requestID, cardID)
	return err
}

func wakeCoordinatorForCardReviewTx(ctx context.Context, tx *sql.Tx, requestID string) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO acp_assignments(request_id,participant,wake,phase) VALUES(?,'coordinator',1,'idle')
 ON CONFLICT(request_id,participant) DO UPDATE SET wake=wake+1`, requestID)
	return err
}

type cardReviewCandidate struct {
	review      domain.CardReview
	request     domain.Request
	projectID   string
	projectRoot string
	requestGoal string
	cardTitle   string
}

func loadPendingCardReviewByIDTx(ctx context.Context, tx *sql.Tx, reviewID string) (*cardReviewCandidate, error) {
	var rawRV, rawReq, rawCard []byte
	var projID, projRoot string
	err := tx.QueryRowContext(ctx, `SELECT cr.record, p.id, p.root_path, r.record, c.record
 FROM card_reviews cr
 JOIN work_requests r ON r.id=cr.request_id
 JOIN projects p ON p.id=r.project_id
 JOIN request_cards c ON c.request_id=cr.request_id AND c.id=cr.card_id
 WHERE cr.id=? AND cr.state='pending'
   AND `+requestUsesTaskResultSQL, reviewID).Scan(&rawRV, &projID, &projRoot, &rawReq, &rawCard)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var rv domain.CardReview
	if err := json.Unmarshal(rawRV, &rv); err != nil {
		return nil, err
	}
	var req domain.Request
	if err := json.Unmarshal(rawReq, &req); err != nil {
		return nil, err
	}
	var card domain.RequestCard
	if err := json.Unmarshal(rawCard, &card); err != nil {
		return nil, err
	}
	return &cardReviewCandidate{
		review:      rv,
		request:     req,
		projectID:   projID,
		projectRoot: projRoot,
		requestGoal: req.Goal,
		cardTitle:   card.Title,
	}, nil
}

func validatePendingCardReviewFreshnessTx(ctx context.Context, tx *sql.Tx, rv domain.CardReview, effectiveMax int) (RequestWorkspace, int, string, error) {
	cardWS, hasWS, err := loadCardWorkspace(ctx, tx, rv.CardID)
	if err != nil {
		return RequestWorkspace{}, 0, "", err
	}
	candRounds, err := countCardConsumedCandidateReviewRoundsTx(ctx, tx, rv.RequestID, rv.CardID)
	if err != nil {
		return RequestWorkspace{}, 0, "", err
	}
	effectiveRound := rv.Round + candRounds
	if effectiveRound > effectiveMax {
		return cardWS, effectiveRound, fmt.Sprintf("card review round limit (%d) reached", effectiveMax), nil
	}
	if !hasWS || cardWS.State != RequestWorkspaceReady {
		return cardWS, effectiveRound, "card workspace changed before review execution", nil
	}
	card, err := requestRecord[domain.RequestCard](tx.QueryRowContext(ctx, "SELECT record FROM request_cards WHERE request_id=? AND id=?", rv.RequestID, rv.CardID))
	if err != nil {
		return cardWS, effectiveRound, "card no longer exists before review execution", nil
	}
	latest, hasRes, err := loadLatestCardResultTx(ctx, tx, rv.RequestID, rv.CardID)
	if err != nil {
		return cardWS, effectiveRound, "", err
	}
	if !hasRes || latest.ResultVersion != rv.ResultVersion || latest.HeadRevision != rv.HeadRevision || card.Version != rv.CardVersion || card.Revision != rv.HeadRevision {
		return cardWS, effectiveRound, "card candidate changed before review execution", nil
	}
	curDeps, depErr := snapshotAcceptedDependencyResultsTx(ctx, tx, rv.RequestID, card.DependsOn)
	if depErr != nil || !slices.Equal(latest.Dependencies, curDeps) {
		return cardWS, effectiveRound, "card dependency version changed before review execution", nil
	}
	unresolved, err := hasBlockingDecisionsForCardTx(ctx, tx, rv.RequestID, rv.CardID, "")
	if err != nil {
		return cardWS, effectiveRound, "", err
	}
	if unresolved {
		return cardWS, effectiveRound, "unresolved owner decisions block card review execution", nil
	}
	return cardWS, effectiveRound, "", nil
}

func stopStalePendingCardReviewTx(ctx context.Context, tx *sql.Tx, clients *domain.CallbackClientRegistry, cand *cardReviewCandidate, effectiveRound, effectiveMax int, staleReason, now string) error {
	rv := &cand.review
	rv.State = domain.RequestReviewError
	rv.StopReason = staleReason
	rv.Diagnostic = &domain.RequestReviewDiagnostic{
		Category:      domain.RequestReviewDiagnosticPreflightFailed,
		Stage:         "preflight",
		ReasonCode:    "preflight_error",
		AppliedLimits: &domain.RequestReviewAppliedLimits{MaxRounds: effectiveMax},
		NextStep:      "fix_config_and_retry",
	}
	if strings.Contains(staleReason, "round limit") {
		rv.Diagnostic.ReasonCode = "round_limit_reached"
	}
	if effectiveRound >= effectiveMax {
		rv.Diagnostic.NextStep = "review_round_limit_reached"
		rv.StopReason = rewriteStopReasonForRoundLimit(rv.StopReason, effectiveMax, fmt.Sprintf("review round limit (%d) reached", effectiveMax))
	}
	rv.FinishedAt = now
	tel := unavailableReviewTelemetry(now)
	rv.Telemetry = &tel
	rec, err := json.Marshal(rv)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE card_reviews SET state='error', claim='', record=? WHERE id=? AND state='pending'", string(rec), rv.ID); err != nil {
		return err
	}
	if err := blockCardReviewAssignmentTx(ctx, tx, rv.RequestID, rv.CardID); err != nil {
		return err
	}
	notice := fmt.Sprintf("Card %s review round %d (%s) stopped before execution: %s.", rv.CardID, rv.Round, rv.ID, rv.StopReason)
	if err := postReviewOwnerNotice(ctx, tx, rv.RequestID, now, notice); err != nil {
		return err
	}
	_, err = insertCardReviewBlockedEventTx(ctx, tx, clients, rv.RequestID, cand.projectID, rv.CardID, rv.ResultVersion, now, rv.ID, domain.RequestReviewError, rv.CardID)
	return err
}

func cardReviewToRequestReviewProjection(rv domain.CardReview) domain.RequestReview {
	return rv.ToRequestReview()
}

func claimCardReviewCandidateTx(ctx context.Context, tx *sql.Tx, clients *domain.CallbackClientRegistry, projectID string, cand *cardReviewCandidate, maxRounds int) (*ClaimedReview, bool, error) {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	effectiveMax, err := effectiveCardReviewMaxRoundsTx(ctx, tx, cand.review.CardID, maxRounds)
	if err != nil {
		return nil, false, err
	}
	cardWS, effectiveRound, staleReason, err := validatePendingCardReviewFreshnessTx(ctx, tx, cand.review, effectiveMax)
	if err != nil {
		return nil, false, err
	}
	if staleReason != "" {
		if err := stopStalePendingCardReviewTx(ctx, tx, clients, cand, effectiveRound, effectiveMax, staleReason, now); err != nil {
			return nil, false, err
		}
		return nil, true, nil
	}
	var priorEarlierCycles int
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM card_reviews WHERE card_id=? AND cycle<?", cand.review.CardID, cand.review.Cycle).Scan(&priorEarlierCycles); err != nil {
		return nil, false, err
	}
	candRounds, err := countCardConsumedCandidateReviewRoundsTx(ctx, tx, cand.review.RequestID, cand.review.CardID)
	if err != nil {
		return nil, false, err
	}
	taskMaxRounds := max(1, effectiveMax-priorEarlierCycles-candRounds)
	claim := uuid.NewV4().String()
	cand.review.State = domain.RequestReviewRunning
	cand.review.StartedAt = now
	cand.review.MaxRounds = effectiveMax
	rec, err := json.Marshal(cand.review)
	if err != nil {
		return nil, false, err
	}
	res, err := tx.ExecContext(ctx, "UPDATE card_reviews SET state='running', claim=?, record=? WHERE id=? AND state='pending' AND claim=''", claim, string(rec), cand.review.ID)
	if err != nil {
		return nil, false, err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return nil, false, err
	}
	contract, err := buildCardReviewContractTx(
		ctx, tx, cand.request,
		cand.review.CardID, cand.review.ResultVersion, cand.review.CardVersion,
		cand.review.HeadRevision, cand.review.ID,
	)
	if err != nil {
		return nil, false, err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE acp_request_queue SET served=1,last_turn="+nextProjectQueueTurnSQL+" WHERE request_id=?", projectID, projectID, cand.review.RequestID); err != nil {
		return nil, false, err
	}
	return &ClaimedReview{
		Review:        cardReviewToRequestReviewProjection(cand.review),
		CardID:        cand.review.CardID,
		ResultVersion: cand.review.ResultVersion,
		ProjectID:     cand.projectID,
		ProjectRoot:   cand.projectRoot,
		Workspace:     cardWS,
		RequestGoal:   cand.requestGoal,
		ReviewPolicy:  cand.request.EffectiveReviewPolicy(),
		TaskContract:  contract,
		CardTitles:    []string{cand.cardTitle},
		Claim:         claim,
		TaskMaxRounds: taskMaxRounds,
	}, false, nil
}

func reviewFinishPassesCompleteGate(finish ReviewFinish) bool {
	return finish.GatePassed && finish.GatingCount == 0 && finish.Sources != nil &&
		len(finish.Sources.Degraded) == 0 && finish.Sources.Expected >= 1 &&
		finish.Sources.Reported == finish.Sources.Expected
}

func verifyPassedCardReviewStillValidTx(ctx context.Context, tx *sql.Tx, rv domain.CardReview, finish ReviewFinish) (bool, error) {
	if !reviewFinishPassesCompleteGate(finish) {
		return false, nil
	}
	var reqState string
	var archived bool
	if err := tx.QueryRowContext(ctx, `SELECT json_extract(r.record,'$.state'), p.archived
 FROM work_requests r JOIN projects p ON p.id=r.project_id WHERE r.id=?`, rv.RequestID).Scan(&reqState, &archived); err != nil {
		return false, err
	}
	if archived || reqState != "in_progress" {
		return false, nil
	}
	cardWS, hasWS, err := loadCardWorkspace(ctx, tx, rv.CardID)
	if err != nil || !hasWS || cardWS.State != RequestWorkspaceReady {
		return false, err
	}
	card, err := requestRecord[domain.RequestCard](tx.QueryRowContext(ctx, "SELECT record FROM request_cards WHERE request_id=? AND id=?", rv.RequestID, rv.CardID))
	if err != nil {
		return false, nil
	}
	latest, hasRes, err := loadLatestCardResultTx(ctx, tx, rv.RequestID, rv.CardID)
	if err != nil || !hasRes {
		return false, err
	}
	if latest.ResultVersion != rv.ResultVersion || latest.HeadRevision != rv.HeadRevision || card.Version != rv.CardVersion || card.Revision != rv.HeadRevision {
		return false, nil
	}
	curDeps, depErr := snapshotAcceptedDependencyResultsTx(ctx, tx, rv.RequestID, card.DependsOn)
	if depErr != nil || !slices.Equal(latest.Dependencies, curDeps) {
		return false, nil
	}
	return true, nil
}

func ensureCardReviewDiagnostic(rv *domain.CardReview, maxRounds int) *domain.RequestReviewDiagnostic {
	if rv.State == domain.RequestReviewPassed {
		rv.Diagnostic = nil
		return nil
	}
	if rv.Diagnostic == nil {
		rv.Diagnostic = defaultReviewDiagnostic(rv.State, maxRounds)
	}
	if rv.Diagnostic.AppliedLimits == nil {
		rv.Diagnostic.AppliedLimits = &domain.RequestReviewAppliedLimits{MaxRounds: maxRounds}
	} else if rv.Diagnostic.AppliedLimits.MaxRounds <= 0 {
		rv.Diagnostic.AppliedLimits.MaxRounds = maxRounds
	}
	return rv.Diagnostic
}

func applyCardReviewOutcomeEffectsTx(ctx context.Context, tx *sql.Tx, clients *domain.CallbackClientRegistry, req domain.Request, rv *domain.CardReview, repeatMatch *domain.CardReviewRepeatMatch, effectiveMax int, now string) error {
	candRounds, err := countCardConsumedCandidateReviewRoundsTx(ctx, tx, rv.RequestID, rv.CardID)
	if err != nil {
		return err
	}
	effectiveRound := rv.Round + candRounds
	diag := ensureCardReviewDiagnostic(rv, effectiveMax)
	switch rv.State {
	case domain.RequestReviewPassed:
		return wakeCoordinatorForCardReviewTx(ctx, tx, rv.RequestID)
	case domain.RequestReviewFailed:
		if req.UsesMVPReviewPolicy() && repeatMatch != nil {
			return stopCardReviewForRepeatCauseTx(ctx, tx, clients, rv, repeatMatch, effectiveRound, effectiveMax, now)
		}
		if effectiveRound >= effectiveMax {
			if diag != nil {
				diag.NextStep = "review_round_limit_reached"
			}
			rv.StopReason = fmt.Sprintf("review round limit (%d) reached with %d gating finding(s)", effectiveMax, rv.GatingCount)
			_, err := stopCardReviewRoundTx(ctx, tx, clients, rv, now, fmt.Sprintf("Card %s review round %d (%s) stopped: %s.", rv.CardID, rv.Round, rv.ID, rv.StopReason), domain.RequestReviewFailed)
			return err
		}
		return wakeCoordinatorForCardReviewTx(ctx, tx, rv.RequestID)
	case domain.RequestReviewDegraded:
		if effectiveRound >= effectiveMax {
			if diag != nil {
				diag.NextStep = "review_round_limit_reached"
			}
			rv.StopReason = rewriteStopReasonForRoundLimit(rv.StopReason, effectiveMax, fmt.Sprintf("review round limit (%d) reached after incomplete report", effectiveMax))
			_, err := stopCardReviewRoundTx(ctx, tx, clients, rv, now, fmt.Sprintf("Card %s review round %d (%s) stopped: %s.", rv.CardID, rv.Round, rv.ID, rv.StopReason), domain.RequestReviewDegraded)
			return err
		}
		if err := postReviewOwnerNotice(ctx, tx, rv.RequestID, now, fmt.Sprintf("Card %s review round %d (%s) returned an incomplete report. Coordinator may request an explicit --retry-of retry.", rv.CardID, rv.Round, rv.ID)); err != nil {
			return err
		}
		if err := wakeCoordinatorForCardReviewTx(ctx, tx, rv.RequestID); err != nil {
			return err
		}
		_, err := insertCardReviewBlockedEventTx(ctx, tx, clients, rv.RequestID, "", rv.CardID, rv.ResultVersion, now, rv.ID, domain.RequestReviewDegraded, "")
		return err
	default:
		if rv.StopReason == "" {
			rv.StopReason = "revmux card review failed"
		}
		if effectiveRound >= effectiveMax {
			if diag != nil {
				diag.NextStep = "review_round_limit_reached"
			}
			rv.StopReason = rewriteStopReasonForRoundLimit(rv.StopReason, effectiveMax, fmt.Sprintf("revmux card review failed (review round limit (%d) reached)", effectiveMax))
		}
		state := domain.RequestReviewError
		if rv.State == domain.RequestReviewInterrupted {
			state = domain.RequestReviewInterrupted
		}
		_, err := stopCardReviewRoundTx(ctx, tx, clients, rv, now, fmt.Sprintf("Card %s review round %d (%s) blocked: %s.", rv.CardID, rv.Round, rv.ID, rv.StopReason), state)
		return err
	}
}

func stopCardReviewRoundTx(ctx context.Context, tx *sql.Tx, clients *domain.CallbackClientRegistry, rv *domain.CardReview, now, notice string, eventState domain.RequestReviewState) (string, error) {
	if err := blockCardReviewAssignmentTx(ctx, tx, rv.RequestID, rv.CardID); err != nil {
		return "", err
	}
	if err := postReviewOwnerNotice(ctx, tx, rv.RequestID, now, notice); err != nil {
		return "", err
	}
	return insertCardReviewBlockedEventTx(ctx, tx, clients, rv.RequestID, "", rv.CardID, rv.ResultVersion, now, rv.ID, eventState, rv.CardID)
}

// FinishCardReview atomically commits the outcome of a running per-card revmux
// round, blocking ONLY that card on failure/exhaustion or an MVP repeat-cause
// stop (without waking the coordinator) while waking the coordinator on pass
// or non-exhausted findings that do not trigger a repeat-cause stop.
func (s *Store) FinishCardReview(ctx context.Context, claimed *ClaimedReview, finish ReviewFinish, maxRounds int) (domain.CardReview, error) {
	if claimed == nil || claimed.Claim == "" || claimed.CardID == "" {
		return domain.CardReview{}, ErrReviewClaimMismatch
	}
	maxRounds = normalizeReviewMaxRounds(maxRounds)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.CardReview{}, err
	}
	defer func() { _ = tx.Rollback() }()

	var raw []byte
	var claim, state string
	err = tx.QueryRowContext(ctx, "SELECT record, claim, state FROM card_reviews WHERE id=?", claimed.Review.ID).Scan(&raw, &claim, &state)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.CardReview{}, ErrReviewClaimMismatch
	}
	if err != nil {
		return domain.CardReview{}, err
	}
	if claim != claimed.Claim || state != string(domain.RequestReviewRunning) {
		return domain.CardReview{}, ErrReviewClaimMismatch
	}
	var rv domain.CardReview
	if err := json.Unmarshal(raw, &rv); err != nil {
		return domain.CardReview{}, err
	}
	effectiveMax, err := effectiveCardReviewMaxRoundsTx(ctx, tx, rv.CardID, maxRounds)
	if err != nil {
		return domain.CardReview{}, err
	}
	if finish.State == domain.RequestReviewPassed {
		valid, err := verifyPassedCardReviewStillValidTx(ctx, tx, rv, finish)
		if err != nil {
			return domain.CardReview{}, err
		}
		if !valid {
			finish.State = domain.RequestReviewError
			finish.GatePassed = false
			finish.StopReason = "card state changed during review"
			finish.Diagnostic = &domain.RequestReviewDiagnostic{
				Category:      domain.RequestReviewDiagnosticExecutionError,
				Stage:         "runtime",
				ReasonCode:    "state_changed",
				AppliedLimits: &domain.RequestReviewAppliedLimits{MaxRounds: effectiveMax},
				NextStep:      "retry_review",
			}
		}
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	rv.State = finish.State
	rv.ExitCode = finish.ExitCode
	rv.GatePassed = finish.GatePassed
	rv.GatingCount = finish.GatingCount
	rv.Sources = normalizeReviewSources(finish.Sources)
	rv.Findings = normalizeReviewFindings(finish.Findings)
	rv.OpenQuestions = finish.OpenQuestions
	rv.FindingsTruncated = finish.FindingsTruncated
	rv.Diagnostic = cloneReviewDiagnostic(finish.Diagnostic)
	rv.StopReason = finish.StopReason
	rv.MaxRounds = effectiveMax
	rv.FinishedAt = now
	tel := normalizeReviewTelemetryForStore(rv.ToRequestReview(), finish.Telemetry, now)
	rv.Telemetry = &tel

	req, repeatMatch, err := annotateFinishedCardReviewTx(ctx, tx, &rv)
	if err != nil {
		return domain.CardReview{}, err
	}
	if err := applyCardReviewOutcomeEffectsTx(ctx, tx, s.CallbackClients(), req, &rv, repeatMatch, effectiveMax, now); err != nil {
		return domain.CardReview{}, err
	}
	updated, err := json.Marshal(rv)
	if err != nil {
		return domain.CardReview{}, err
	}
	res, err := tx.ExecContext(ctx, "UPDATE card_reviews SET state=?, claim='', record=? WHERE id=? AND claim=?", string(rv.State), string(updated), rv.ID, claimed.Claim)
	if err != nil {
		return domain.CardReview{}, err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return domain.CardReview{}, ErrReviewClaimMismatch
	}
	return rv, tx.Commit()
}

func annotateFinishedCardReviewTx(ctx context.Context, tx *sql.Tx, rv *domain.CardReview) (domain.Request, *domain.CardReviewRepeatMatch, error) {
	req, err := requestRecord[domain.Request](tx.QueryRowContext(ctx, "SELECT record FROM work_requests WHERE id=?", rv.RequestID))
	if err != nil {
		return domain.Request{}, nil, err
	}
	priorTimeline, err := loadCardVerifiedReviewTimelineTx(ctx, tx, rv.RequestID, rv.CardID, rv.ID)
	if err != nil {
		return domain.Request{}, nil, err
	}
	coordLinks, err := loadCardReworkCauseLinksTx(ctx, tx, rv.RequestID, rv.CardID, rv.CardVersion)
	if err != nil {
		return domain.Request{}, nil, err
	}
	return req, domain.AnnotateCardReviewWithLinks(rv, priorTimeline, coordLinks), nil
}

type reconciledCardReviewRow struct {
	review    domain.CardReview
	projectID string
}

func resolveReconciledCardReviewMaxRoundsTx(ctx context.Context, tx *sql.Tx, cardID, projectID string, storedMax int, projectMaxRounds map[string]int) (int, error) {
	if projectMaxRounds != nil && projectMaxRounds[projectID] > 0 {
		return effectiveCardReviewMaxRoundsTx(ctx, tx, cardID, projectMaxRounds[projectID])
	}
	if storedMax > 0 {
		return min(storedMax, domain.MaxEffectiveReviewMaxRounds), nil
	}
	return effectiveCardReviewMaxRoundsTx(ctx, tx, cardID, DefaultReviewMaxRounds)
}

func recoverCardReviewsTx(ctx context.Context, tx *sql.Tx, clients *domain.CallbackClientRegistry, projectMaxRounds map[string]int) error {
	hasTbl, err := hasTable(ctx, tx, "card_reviews")
	if err != nil || !hasTbl {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT cr.record, r.project_id
 FROM card_reviews cr
 JOIN work_requests r ON r.id=cr.request_id
 WHERE cr.state='running' ORDER BY cr.rowid`)
	if err != nil {
		return err
	}
	var interrupted []reconciledCardReviewRow
	for rows.Next() {
		var raw []byte
		var projectID string
		if err := rows.Scan(&raw, &projectID); err != nil {
			_ = rows.Close()
			return err
		}
		var rv domain.CardReview
		if err := json.Unmarshal(raw, &rv); err != nil {
			_ = rows.Close()
			return err
		}
		interrupted = append(interrupted, reconciledCardReviewRow{review: rv, projectID: projectID})
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	for _, row := range interrupted {
		rv := row.review
		maxRounds, err := resolveReconciledCardReviewMaxRoundsTx(ctx, tx, rv.CardID, row.projectID, rv.MaxRounds, projectMaxRounds)
		if err != nil {
			return err
		}
		candRounds, err := countCardConsumedCandidateReviewRoundsTx(ctx, tx, rv.RequestID, rv.CardID)
		if err != nil {
			return err
		}
		rv.State = domain.RequestReviewInterrupted
		rv.GatePassed = false
		rv.FinishedAt = now
		rv.MaxRounds = maxRounds
		rv.StopReason = "card review interrupted by daemon restart; outcome unknown"
		diag := domain.RequestReviewDiagnostic{
			Category:      domain.RequestReviewDiagnosticInterrupted,
			Stage:         "runtime",
			ReasonCode:    "daemon_restart",
			AppliedLimits: &domain.RequestReviewAppliedLimits{MaxRounds: maxRounds},
			NextStep:      "inspect_and_retry",
		}
		if rv.Round+candRounds >= maxRounds {
			diag.NextStep = "review_round_limit_reached"
			rv.StopReason = rewriteStopReasonForRoundLimit(rv.StopReason, maxRounds, fmt.Sprintf("review round limit (%d) reached", maxRounds))
		}
		rv.Diagnostic = &diag
		rec, err := json.Marshal(rv)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE card_reviews SET state='interrupted', claim='', record=? WHERE id=?", string(rec), rv.ID); err != nil {
			return err
		}
		if _, err := stopCardReviewRoundTx(ctx, tx, clients, &rv, now, fmt.Sprintf("Card %s review round %d (%s) interrupted by daemon restart: %s.", rv.CardID, rv.Round, rv.ID, rv.StopReason), domain.RequestReviewInterrupted); err != nil {
			return err
		}
	}
	return nil
}

func reconcileUnservicedCardReviewsTx(ctx context.Context, tx *sql.Tx, clients *domain.CallbackClientRegistry, servicedProjects map[string]bool, projectMaxRounds map[string]int) error {
	hasTbl, err := hasTable(ctx, tx, "card_reviews")
	if err != nil || !hasTbl {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT cr.record, r.project_id
 FROM card_reviews cr
 JOIN work_requests r ON r.id=cr.request_id
 WHERE cr.state='pending' ORDER BY cr.rowid`)
	if err != nil {
		return err
	}
	var unserviced []reconciledCardReviewRow
	for rows.Next() {
		var raw []byte
		var projectID string
		if err := rows.Scan(&raw, &projectID); err != nil {
			_ = rows.Close()
			return err
		}
		if servicedProjects[projectID] {
			continue
		}
		var rv domain.CardReview
		if err := json.Unmarshal(raw, &rv); err != nil {
			_ = rows.Close()
			return err
		}
		unserviced = append(unserviced, reconciledCardReviewRow{review: rv, projectID: projectID})
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	for _, row := range unserviced {
		rv := row.review
		maxRounds, err := resolveReconciledCardReviewMaxRoundsTx(ctx, tx, rv.CardID, row.projectID, rv.MaxRounds, projectMaxRounds)
		if err != nil {
			return err
		}
		candRounds, err := countCardConsumedCandidateReviewRoundsTx(ctx, tx, rv.RequestID, rv.CardID)
		if err != nil {
			return err
		}
		rv.State = domain.RequestReviewError
		rv.GatePassed = false
		rv.FinishedAt = now
		rv.MaxRounds = maxRounds
		rv.StopReason = "trusted revmux review worker is not configured for project on daemon startup"
		diag := domain.RequestReviewDiagnostic{
			Category:      domain.RequestReviewDiagnosticPreflightFailed,
			Stage:         "preflight",
			ReasonCode:    "worker_unconfigured",
			AppliedLimits: &domain.RequestReviewAppliedLimits{MaxRounds: maxRounds},
			NextStep:      "fix_config_and_retry",
		}
		if rv.Round+candRounds >= maxRounds {
			diag.NextStep = "review_round_limit_reached"
			rv.StopReason = rewriteStopReasonForRoundLimit(rv.StopReason, maxRounds, fmt.Sprintf("review round limit (%d) reached", maxRounds))
		}
		rv.Diagnostic = &diag
		tel := unavailableReviewTelemetry(now)
		rv.Telemetry = &tel
		rec, err := json.Marshal(rv)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE card_reviews SET state='error', claim='', record=? WHERE id=? AND state='pending'", string(rec), rv.ID); err != nil {
			return err
		}
		if _, err := stopCardReviewRoundTx(ctx, tx, clients, &rv, now, fmt.Sprintf("Card %s review round %d (%s) stopped on daemon startup: %s.", rv.CardID, rv.Round, rv.ID, rv.StopReason), domain.RequestReviewError); err != nil {
			return err
		}
	}
	return nil
}
