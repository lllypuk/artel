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

	"github.com/lllypuk/artel/internal/domain"
)

type CloseExternalRequestInput struct {
	Reason           string `json:"reason"`
	Revision         string `json:"revision"`
	BlockEventID     string `json:"block_event_id,omitempty"`
	ExpectedReviewID string `json:"expected_review_id,omitempty"`
	CancelFlow       bool   `json:"cancel_flow,omitempty"`
}

func migrateExternalRequestClosure(ctx context.Context, tx *sql.Tx, version int) error {
	if version >= 29 {
		return nil
	}
	if version >= 14 {
		// Copy explicit sequences and preserve the high-water mark, including for
		// a database whose highest event was removed.
		_, err := tx.ExecContext(ctx, `
ALTER TABLE request_events RENAME TO request_events_v28;
DROP INDEX IF EXISTS request_events_request_seq;
DROP INDEX IF EXISTS request_events_project_seq;
`+requestEventsSchema+`
INSERT INTO request_events(seq,event_id,request_id,project_id,kind,occurred_at,record)
 SELECT seq,event_id,request_id,project_id,kind,occurred_at,record FROM request_events_v28 ORDER BY seq;
DELETE FROM sqlite_sequence WHERE name='request_events';
INSERT INTO sqlite_sequence(name,seq)
 SELECT 'request_events',seq FROM sqlite_sequence WHERE name='request_events_v28';
DROP TABLE request_events_v28;`)
		if err != nil {
			return fmt.Errorf("upgrade request event kinds: %w", err)
		}
	}
	if version >= 21 {
		_, err := tx.ExecContext(ctx, `
DROP INDEX IF EXISTS work_requests_open_row;
DROP INDEX IF EXISTS work_requests_open_project;
DROP INDEX IF EXISTS work_requests_done_row;
`+overviewIndexesSchema)
		if err != nil {
			return fmt.Errorf("upgrade request lifecycle indexes: %w", err)
		}
	}
	_, err := tx.ExecContext(ctx, "PRAGMA user_version=29")
	return err
}

// CloseExternalRequest records an owner closure against an observed block or
// an exhausted, unblocked, idle mandatory review limit.
// The write transaction fences executor claims and owner wake-ups.
func (s *Store) CloseExternalRequest(ctx context.Context, requestID, key string, in CloseExternalRequestInput) (Result, error) {
	return s.CloseExternalRequestWithPolicy(ctx, requestID, key, in, nil)
}

func validateCloseExternalInput(requestID, key string, in CloseExternalRequestInput) error {
	if !observerUUID(requestID) || !observerUUID(key) {
		return domain.Invalid("canonical request and idempotency UUIDs required")
	}
	if !domain.ValidGitRevision(in.Revision) || !validResultText(in.Reason, 8192, true) {
		return domain.Invalid("full Git revision and nonempty reason required")
	}
	hasBlock := in.BlockEventID != ""
	hasReview := in.ExpectedReviewID != ""
	if hasBlock == hasReview {
		return domain.Invalid("specify exactly one of block_event_id or expected_review_id")
	}
	if hasBlock && !observerUUID(in.BlockEventID) {
		return domain.Invalid("canonical block_event_id UUID required")
	}
	if hasReview && !observerUUID(in.ExpectedReviewID) {
		return domain.Invalid("canonical expected_review_id UUID required")
	}
	return nil
}

// CloseExternalRequestWithPolicy records an owner external closure using the
// live project review policy when validating review-limit closures.
func (s *Store) CloseExternalRequestWithPolicy(ctx context.Context, requestID, key string, in CloseExternalRequestInput, policy *ReviewPolicy) (Result, error) {
	in.Reason = strings.TrimSpace(in.Reason)
	if err := validateCloseExternalInput(requestID, key, in); err != nil {
		return Result{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = tx.Rollback() }()
	m := Mutation{
		Key: key, Method: http.MethodPut,
		Path: "/acp/v1/requests/" + requestID + "/close-external",
		Hash: observerHash(in),
	}
	if replay, found, err := resultReplay(ctx, tx, m, false); err != nil || found {
		return replay, err
	}
	req, err := loadWorkRequestTx(ctx, tx, requestID)
	if err != nil {
		return Result{}, err
	}
	t := requestTx{ctx: ctx, tx: tx, RequestTarget: RequestTarget{RequestID: requestID}, request: req}
	if err := t.validateExternalClosurePreconditions(in, policy); err != nil {
		return Result{}, err
	}
	required, err := t.effectiveReviewRequired()
	if err != nil {
		return Result{}, err
	}
	t.now = s.acpNow().UTC().Format(time.RFC3339Nano)
	closure := domain.ExternalRequestClosure{
		RequestID: requestID, Reason: in.Reason, ClosedAt: t.now, Revision: in.Revision,
		BlockEventID: in.BlockEventID, ReviewID: in.ExpectedReviewID,
	}
	if err := applyExternalClosureFlowTx(ctx, tx, requestID, in, t.now, &closure); err != nil {
		return Result{}, err
	}
	if err := t.persistExternalClosure(closure, required); err != nil {
		return Result{}, err
	}
	body, err := json.Marshal(closure)
	if err != nil {
		return Result{}, err
	}
	result := Result{Status: http.StatusOK, Body: body}
	if err := resultReceipt(ctx, tx, m, result); err != nil {
		return Result{}, err
	}
	return result, tx.Commit()
}

func (t *requestTx) validateExternalClosurePreconditions(in CloseExternalRequestInput, policy *ReviewPolicy) error {
	if err := t.requireSupportedProtocol(); err != nil {
		return err
	}
	if err := t.writableProject(t.request.ProjectID); err != nil {
		return err
	}
	if t.request.State != "in_progress" {
		return domain.Conflict("request must be in progress")
	}
	evidence, found, err := loadExternalCompletionRowTx(t.ctx, t.tx, t.RequestID)
	if err != nil {
		return err
	}
	if !found || evidence.Claimed.Revision != in.Revision {
		return domain.Conflict("recorded external completion must match the confirmed revision")
	}
	if in.BlockEventID != "" {
		return confirmExternalClosureBlockTx(t.ctx, t.tx, t.RequestID, in.BlockEventID)
	}
	return t.confirmExternalClosureReviewLimitTx(in.ExpectedReviewID, policy)
}

func (t *requestTx) persistExternalClosure(closure domain.ExternalRequestClosure, reviewRequired bool) error {
	t.request.State = domain.RequestClosedExternal
	t.request.ExternalClosure = &closure
	t.request.Result = nil
	t.request.ReviewRequired = reviewRequired
	hasClosedAt, err := hasColumn(t.ctx, t.tx, "work_requests", "closed_at")
	if err != nil {
		return err
	}
	if hasClosedAt {
		if err := t.write("UPDATE work_requests SET record=?,review_required=?,closed_at=? WHERE id=?", t.request, reviewRequired, normalizeClosedAtUTC(closure.ClosedAt), t.RequestID); err != nil {
			return err
		}
	} else {
		if err := t.write("UPDATE work_requests SET record=?,review_required=? WHERE id=?", t.request, reviewRequired, t.RequestID); err != nil {
			return err
		}
	}
	if err := t.supersedeRequestSignals(); err != nil {
		return err
	}
	return insertRequestEventTx(t.ctx, t.tx, domain.RequestEvent{
		Kind: domain.RequestEventClosedExternal, RequestID: t.RequestID, ProjectID: t.request.ProjectID, OccurredAt: t.now,
	})
}

func confirmExternalClosureNoActiveWorkTx(ctx context.Context, tx *sql.Tx, requestID string) error {
	return confirmExternalClosureNoActiveWorkWithOptTx(ctx, tx, requestID, false)
}

func confirmExternalClosureNoActiveWorkWithOptTx(ctx context.Context, tx *sql.Tx, requestID string, ignoreActiveTurn bool) error {
	if open, err := hasOpenCandidateCommitIntentTx(ctx, tx, requestID); err != nil {
		return err
	} else if open {
		return domain.Conflict("request has an open candidate commit submission pending finalization")
	}
	var active bool
	if ignoreActiveTurn {
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM request_reviews WHERE request_id=? AND state IN ('pending','running'))`,
			requestID).Scan(&active); err != nil {
			return err
		}
	} else {
		if err := tx.QueryRowContext(ctx, `SELECT
 EXISTS(SELECT 1 FROM acp_assignments WHERE request_id=? AND phase IN ('setup','running'))
 OR EXISTS(SELECT 1 FROM request_reviews WHERE request_id=? AND state IN ('pending','running'))`,
			requestID, requestID).Scan(&active); err != nil {
			return err
		}
	}
	if active {
		return domain.Conflict("request has active ACP work or a pending or running review")
	}
	if activeChecks, err := hasActiveAcceptanceChecksTx(ctx, tx, requestID); err != nil {
		return err
	} else if activeChecks {
		return domain.Conflict("request has active acceptance checks")
	}
	if err := confirmNoActiveCardReviewsOrChecksTx(ctx, tx, requestID); err != nil {
		return err
	}
	if activeTechOp, err := hasActiveTechOpTx(ctx, tx, requestID); err != nil {
		return err
	} else if activeTechOp {
		return domain.Conflict("request has an active technical operation")
	}
	if hasResearchTbl, err := hasTable(ctx, tx, "request_research_attempts"); err != nil {
		return err
	} else if hasResearchTbl {
		var activeResearch bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM request_research_attempts WHERE request_id=? AND active=1)", requestID).Scan(&activeResearch); err != nil {
			return err
		}
		if activeResearch {
			return domain.Conflict("request has active plan research")
		}
	}
	return nil
}

func confirmNoActiveCardReviewsOrChecksTx(ctx context.Context, tx *sql.Tx, requestID string) error {
	for _, check := range []struct {
		table, query, msg string
	}{
		{"card_reviews", `SELECT EXISTS(SELECT 1 FROM card_reviews WHERE request_id=? AND state IN ('pending','running'))`, "request has active ACP work or a pending or running review"},
		{"card_acceptance_runs", `SELECT EXISTS(SELECT 1 FROM card_acceptance_runs WHERE request_id=? AND state IN ('queued','running') AND superseded_by='')`, "request has active acceptance checks"},
		{"card_deliveries", `SELECT EXISTS(SELECT 1 FROM card_deliveries WHERE request_id=? AND state='in_progress')`, "request has an active card delivery in progress"},
	} {
		exists, err := hasTable(ctx, tx, check.table)
		if err != nil {
			return err
		}
		if !exists {
			continue
		}
		var busy bool
		if err := tx.QueryRowContext(ctx, check.query, requestID).Scan(&busy); err != nil {
			return err
		}
		if busy {
			return domain.Conflict(check.msg)
		}
	}
	return nil
}

func confirmExternalClosureBlockTx(ctx context.Context, tx *sql.Tx, requestID, eventID string) error {
	if err := confirmExternalClosureNoActiveWorkTx(ctx, tx, requestID); err != nil {
		return err
	}
	block := domain.BlockReaction{RequestID: requestID, EventID: eventID}
	var cardID, checkRunID, checkState string
	err := tx.QueryRowContext(ctx, `SELECT
 coalesce(json_extract(record,'$.block_source'),''),
 coalesce(json_extract(record,'$.participant'),''),
 coalesce(json_extract(record,'$.review_id'),''),
 coalesce(json_extract(record,'$.card_id'),''),
 coalesce(json_extract(record,'$.check_run_id'),''),
 coalesce(json_extract(record,'$.check_state'),'')
 FROM request_events WHERE event_id=? AND request_id=? AND kind='work_blocked'`,
		eventID, requestID).Scan(&block.BlockSource, &block.Participant, &block.ReviewID, &cardID, &checkRunID, &checkState)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && block.Participant == "") {
		return domain.Conflict("confirmed event must identify a current blocked assignment")
	}
	if err != nil {
		return err
	}
	if block.BlockSource == domain.RequestBlockSourceAcceptanceCheck && cardID != "" && checkRunID != "" && checkState != "" {
		block.SourceID = cardAcceptanceSourceID(cardID, checkRunID, checkState)
	}
	current, err := workBlockReactionSourceActiveTx(ctx, tx, block)
	if err != nil {
		return err
	}
	if !current {
		return domain.Conflict("confirmed block is no longer current")
	}
	return nil
}

func hasPendingScheduledACPWorkTx(ctx context.Context, tx *sql.Tx, requestID string) (bool, error) {
	hasACP, err := hasTable(ctx, tx, "acp_assignments")
	if err != nil || !hasACP {
		return false, err
	}
	var pending bool
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(
 SELECT 1 FROM acp_assignments a
 JOIN work_requests r ON r.id=a.request_id
 LEFT JOIN request_cards c ON c.request_id=r.id AND c.id=a.participant
 WHERE a.request_id=?
  AND (a.participant!='coordinator' OR coalesce(json_extract(r.record,'$.execution_mode'),'coordinator')!='direct')
  AND (
   a.directed=1
   OR a.setup_retry_after_ms IS NOT NULL
   OR (a.wake>a.consumed AND (a.participant='coordinator' OR `+developerWorkRunnable+`))
  )
)`, requestID).Scan(&pending)
	return pending, err
}

func (t *requestTx) checkIdleForUnblockedExternalClosureTx() error {
	return t.checkIdleForUnblockedExternalClosureWithOptTx(false)
}

func (t *requestTx) checkIdleForUnblockedExternalClosureWithOptTx(ignoreActiveTurn bool) error {
	if err := confirmExternalClosureNoActiveWorkWithOptTx(t.ctx, t.tx, t.RequestID, ignoreActiveTurn); err != nil {
		return err
	}
	var blocked bool
	if err := t.tx.QueryRowContext(t.ctx, "SELECT EXISTS(SELECT 1 FROM acp_assignments WHERE request_id=? AND phase='blocked')", t.RequestID).Scan(&blocked); err != nil {
		return err
	}
	if blocked {
		return domain.Conflict("request has an active blocked assignment; close with block_event_id")
	}
	if pending, err := hasPendingScheduledACPWorkTx(t.ctx, t.tx, t.RequestID); err != nil {
		return err
	} else if pending {
		return domain.Conflict("request has pending scheduled ACP work")
	}
	if t.request.IsDirectMode() {
		var pendingCard bool
		if err := t.tx.QueryRowContext(t.ctx, "SELECT EXISTS(SELECT 1 FROM request_cards WHERE request_id=? AND coalesce(json_extract(record,'$.review_status'),'')=?)", t.RequestID, domain.CardReviewStatusPendingReview).Scan(&pendingCard); err != nil {
			return err
		}
		if pendingCard {
			return domain.Conflict("request has a submitted card pending direct orchestration")
		}
	}
	if unresolved, err := t.hasUnresolvedDecisions(); err != nil {
		return err
	} else if unresolved {
		return domain.Conflict("request has open owner decisions")
	}
	return nil
}

func (t *requestTx) confirmExternalClosureReviewLimitTx(expectedReviewID string, policy *ReviewPolicy) error {
	if err := t.checkIdleForUnblockedExternalClosureTx(); err != nil {
		return err
	}
	required, err := t.effectiveReviewRequired()
	if err != nil {
		return err
	}
	if !required {
		return domain.Conflict("revmux review is not enabled for this request")
	}
	if t.request.UsesTaskResult() {
		return t.confirmTaskResultExternalClosureReviewLimitTx(expectedReviewID, policy)
	}
	history, err := t.loadRequestReviews()
	if err != nil {
		return err
	}
	if len(history) == 0 || history[len(history)-1].ID != expectedReviewID {
		return domain.Conflict("expected_review_id does not match latest review round")
	}
	latest := history[len(history)-1]
	if latest.State == domain.RequestReviewPassed {
		return domain.Conflict("latest review round passed; close normally instead of review-limit close-external")
	}
	candRounds, err := countConsumedCandidateReviewRoundsTx(t.ctx, t.tx, t.RequestID)
	if err != nil {
		return err
	}
	grantedExtra, err := countReviewGrantRoundsTx(t.ctx, t.tx, t.RequestID)
	if err != nil {
		return err
	}
	baseMax, err := resolveBudgetBaseMaxRoundsTx(t.ctx, t.tx, t.RequestID, policy, grantedExtra)
	if err != nil {
		return err
	}
	effectiveMax := min(baseMax+grantedExtra, domain.MaxEffectiveReviewMaxRounds)
	if len(history)+candRounds < effectiveMax {
		return domain.Conflict("review round budget is not exhausted")
	}
	return nil
}

func lookupCardIDForCardReviewTx(ctx context.Context, tx *sql.Tx, requestID, reviewID string) (string, bool, error) {
	hasTbl, err := hasTable(ctx, tx, "card_reviews")
	if err != nil || !hasTbl {
		return "", false, err
	}
	var cardID string
	err = tx.QueryRowContext(ctx, `SELECT card_id FROM card_reviews WHERE request_id=? AND id=? LIMIT 1`, requestID, reviewID).Scan(&cardID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return cardID, true, nil
}

func confirmNoUnknownCardDeliveriesTx(ctx context.Context, tx *sql.Tx, requestID string) error {
	hasTbl, err := hasTable(ctx, tx, "card_deliveries")
	if err != nil || !hasTbl {
		return err
	}
	var unknown bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM card_deliveries WHERE request_id=? AND state IN ('in_progress','unknown'))`, requestID).Scan(&unknown); err != nil {
		return err
	}
	if unknown {
		return domain.Conflict("request has an active or unresolved card delivery")
	}
	return nil
}

func (t *requestTx) confirmTaskResultSiblingsClosedForExternalClosureTx(targetCardID string) error {
	cards, err := loadAllRequestCardsTx(t.ctx, t.tx, t.RequestID)
	if err != nil {
		return err
	}
	states, err := loadCardResultStatesByRequestTx(t.ctx, t.tx, t.RequestID)
	if err != nil {
		return err
	}
	for _, c := range cards {
		if c.ID == targetCardID {
			continue
		}
		st, hasSt := states[c.ID]
		if !cardDeliverySatisfiedForClose(c, st, hasSt) {
			return domain.Conflict("request has unfinished sibling cards")
		}
	}
	return nil
}

func (t *requestTx) confirmTaskResultExternalClosureReviewLimitTx(expectedReviewID string, policy *ReviewPolicy) error {
	activeStops, err := loadActiveRepeatStopReviewRefsTx(t.ctx, t.tx, t.RequestID)
	if err != nil {
		return err
	}
	if len(activeStops) > 0 {
		return domain.Conflict("request has an active card review repeat stop; clear repeat-stop or close with block_event_id")
	}
	if err := confirmNoUnknownCardDeliveriesTx(t.ctx, t.tx, t.RequestID); err != nil {
		return err
	}
	cardID, found, err := lookupCardIDForCardReviewTx(t.ctx, t.tx, t.RequestID, expectedReviewID)
	if err != nil {
		return err
	}
	if !found {
		return domain.Conflict("expected_review_id does not match latest review round")
	}
	targetCard, err := t.card(cardID)
	if err != nil {
		return err
	}
	if targetCard.Spec.EffectiveDeliverableKind() != domain.DeliverableKindGit {
		return domain.Conflict("revmux review is not enabled for this card")
	}
	if err := t.rejectAlreadyAcceptedCardReviewTx(targetCard); err != nil {
		return err
	}
	history, err := loadCardReviewsTx(t.ctx, t.tx, t.RequestID, cardID)
	if err != nil {
		return err
	}
	if len(history) == 0 || history[len(history)-1].ID != expectedReviewID {
		return domain.Conflict("expected_review_id does not match latest review round")
	}
	if history[len(history)-1].State == domain.RequestReviewPassed {
		return domain.Conflict("latest review round passed; close normally instead of review-limit close-external")
	}
	candRounds, err := countCardConsumedCandidateReviewRoundsTx(t.ctx, t.tx, t.RequestID, cardID)
	if err != nil {
		return err
	}
	grantedExtra, err := countCardReviewGrantRoundsTx(t.ctx, t.tx, cardID)
	if err != nil {
		return err
	}
	baseMax := resolveCardBudgetBaseMaxRoundsTx(history, policy, grantedExtra)
	effectiveMax := min(baseMax+grantedExtra, domain.MaxEffectiveReviewMaxRounds)
	if len(history)+candRounds < effectiveMax {
		return domain.Conflict("review round budget is not exhausted")
	}
	return t.confirmTaskResultSiblingsClosedForExternalClosureTx(cardID)
}

func loadFlowUnitByRequestTx(ctx context.Context, tx *sql.Tx, requestID string) (domain.FlowUnit, bool, error) {
	var unitID string
	err := tx.QueryRowContext(ctx, "SELECT unit_id FROM flow_attempts WHERE request_id=?", requestID).Scan(&unitID)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.FlowUnit{}, false, nil
	}
	if err != nil {
		return domain.FlowUnit{}, false, err
	}
	return loadFlowUnitTx(ctx, tx, unitID)
}

func applyExternalClosureFlowTx(ctx context.Context, tx *sql.Tx, requestID string, in CloseExternalRequestInput, nowStr string, closure *domain.ExternalRequestClosure) error {
	flowUnit, hasFlowUnit, err := loadFlowUnitByRequestTx(ctx, tx, requestID)
	if err != nil {
		return err
	}
	if !hasFlowUnit {
		if in.CancelFlow {
			return domain.Conflict("request is not linked to a flow unit")
		}
		return nil
	}
	closure.FlowUnitID = flowUnit.ID
	if !in.CancelFlow {
		closure.FlowOutcomeAtClose = externalClosureFlowOutcome(flowUnit.Outcome)
		return nil
	}
	if err := validateExternalClosureFlowCancel(flowUnit, requestID); err != nil {
		return err
	}
	if _, err := persistFlowCancelTx(ctx, tx, flowUnit.ID, requestID, in.Reason, nowStr); err != nil {
		return err
	}
	closure.FlowCancelled = true
	closure.FlowOutcomeAtClose = string(domain.FlowOutcomeCancelled)
	return nil
}

func validateExternalClosureFlowCancel(unit domain.FlowUnit, requestID string) error {
	if unit.CurrentRequestID != requestID {
		return domain.Conflict("cancel must reference the latest attempt request of the flow unit")
	}
	switch unit.Outcome {
	case domain.FlowOutcomeDelivered:
		return domain.Conflict("flow unit already delivered")
	case domain.FlowOutcomeCancelled:
		return domain.Conflict("flow unit already cancelled")
	default:
		return nil
	}
}

func externalClosureFlowOutcome(outcome domain.FlowOutcome) string {
	switch outcome {
	case domain.FlowOutcomeDelivered:
		return string(domain.FlowOutcomeDelivered)
	case domain.FlowOutcomeCancelled:
		return string(domain.FlowOutcomeCancelled)
	default:
		return "open"
	}
}
