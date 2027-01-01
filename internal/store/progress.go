package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"

	"github.com/lllypuk/artel/internal/domain"
)

type progressReadOpts struct {
	CandidateInvalid bool
	AcceptancePolicy *AcceptanceCheckPolicy
	CallerClaim      string
}

func buildRequestProgressTx(
	ctx context.Context,
	tx *sql.Tx,
	req domain.Request,
	criteria *domain.RequestAcceptanceCriteria,
	outcomes []domain.AcceptanceCheckOutcome,
	candidateRev string,
) (domain.RequestProgressSummary, error) {
	return buildRequestProgressTxWithOpts(ctx, tx, req, criteria, outcomes, candidateRev, progressReadOpts{})
}

func filterCriteriaForOutcomes(criteria *domain.RequestAcceptanceCriteria, outcomes []domain.AcceptanceCheckOutcome) *domain.RequestAcceptanceCriteria {
	if criteria == nil || len(outcomes) == 0 {
		return nil
	}
	present := make(map[string]bool, len(outcomes))
	for _, oc := range outcomes {
		present[oc.CheckID] = true
	}
	filtered := make([]domain.AcceptanceCheckSpec, 0, len(outcomes))
	for _, chk := range criteria.Checks {
		if present[chk.ID] {
			filtered = append(filtered, chk)
		}
	}
	if len(filtered) == 0 {
		return nil
	}
	cp := *criteria
	cp.Checks = filtered
	return &cp
}

func resolveTaskResultProgressReviewTx(
	ctx context.Context,
	tx *sql.Tx,
	req domain.Request,
	cardsByID map[string]domain.RequestCard,
	allReady bool,
) (reviewRequired, reviewSatisfied bool, err error) {
	rt := requestTx{ctx: ctx, tx: tx, RequestTarget: RequestTarget{RequestID: req.ID}, request: req}
	reqRequired, err := rt.resolvedReviewRequired()
	if err != nil {
		return false, false, err
	}
	hasGit := len(cardsByID) == 0
	for _, c := range cardsByID {
		if c.Spec.EffectiveDeliverableKind() != domain.DeliverableKindArtifact {
			hasGit = true
			break
		}
	}
	if !reqRequired || !hasGit {
		return false, allReady, nil
	}
	if req.State == "done" && req.Result != nil {
		return true, true, nil
	}
	if !allReady {
		return true, false, nil
	}
	for _, c := range cardsByID {
		if c.Spec.EffectiveDeliverableKind() == domain.DeliverableKindArtifact {
			continue
		}
		st, hasState, err := loadCardResultStateTx(ctx, tx, c.ID)
		if err != nil {
			return true, false, err
		}
		ver := st.AcceptedResultVersion
		if !hasState || ver < 1 {
			ver = st.LatestResultVersion
		}
		res, hasRes, err := loadCardResultByVersionTx(ctx, tx, req.ID, c.ID, ver)
		if err != nil {
			return true, false, err
		}
		if !hasRes || res.HeadRevision == "" {
			return true, false, nil
		}
		if err := verifyCardLatestReviewPassedTx(ctx, tx, c.ID, res, "closing request"); err != nil {
			if isExpectedStaleConflict(err) {
				return true, false, nil
			}
			return true, false, err
		}
	}
	return true, true, nil
}

func buildTaskResultRequestProgressTx(
	ctx context.Context,
	tx *sql.Tx,
	req domain.Request,
	cardsByID map[string]domain.RequestCard,
	criteria *domain.RequestAcceptanceCriteria,
	outcomes []domain.AcceptanceCheckOutcome,
	opts progressReadOpts,
	blocked, checkAdmissionBlocked, activeChecks bool,
	reworkCards, reverifyCards, pendingConsultation int,
) (domain.RequestProgressSummary, error) {
	tp, err := computeRequestTaskProgressTx(ctx, tx, req.ID)
	if err != nil {
		return domain.RequestProgressSummary{}, err
	}
	allReady := tp.Total > 0 && tp.Completed == tp.Total && tp.Remaining == 0
	checksTotal := len(outcomes)
	verifierUnavailReason := ""
	if checksTotal > 0 {
		applicableCriteria := filterCriteriaForOutcomes(criteria, outcomes)
		_, verifierUnavailReason = progressCriteriaPolicySummary(applicableCriteria, opts.AcceptancePolicy, outcomes)
	}
	reviewRequired, reviewSatisfied, err := resolveTaskResultProgressReviewTx(ctx, tx, req, cardsByID, allReady)
	if err != nil {
		return domain.RequestProgressSummary{}, err
	}
	return domain.BuildRequestProgressSummary(domain.RequestProgressInput{
		State:                     req.State,
		HasResult:                 req.Result != nil,
		Blocked:                   blocked,
		CheckAdmissionBlocked:     checkAdmissionBlocked,
		TotalCards:                tp.Total,
		AcceptedCards:             tp.Completed,
		ReworkCards:               reworkCards,
		ReverifyCards:             reverifyCards,
		PendingConsultationCards:  pendingConsultation,
		HasCandidateRevision:      allReady,
		ActiveChecksRunning:       activeChecks,
		PerCardChecks:             true,
		VerifierUnavailableReason: verifierUnavailReason,
		ChecksTotal:               checksTotal,
		CheckOutcomes:             outcomes,
		ReviewRequired:            reviewRequired,
		ReviewSatisfied:           reviewSatisfied,
	}), nil
}

func summarizeProgressCardCounts(req domain.Request, cardsByID map[string]domain.RequestCard) (acceptedCards, reworkCards, reverifyCards, pendingConsultation int) {
	memo := make(map[string]bool, len(cardsByID))
	visiting := make(map[string]bool, len(cardsByID))
	for id, c := range cardsByID {
		if c.InConsultation() {
			pendingConsultation++
		}
		switch c.ReviewStatus {
		case domain.CardReviewStatusReworkRequested:
			reworkCards++
		case domain.CardReviewStatusReverifyRequired:
			reverifyCards++
		}
		switch {
		case req.State == "done":
			if c.State == "done" {
				acceptedCards++
			}
		case req.UsesReviewFlow():
			if cardAcceptanceValidForProtocol(req.ProtocolVersion, id, cardsByID, memo, visiting) {
				acceptedCards++
			}
		case c.State == "done":
			acceptedCards++
		}
	}
	return acceptedCards, reworkCards, reverifyCards, pendingConsultation
}

func buildRequestProgressTxWithOpts(
	ctx context.Context,
	tx *sql.Tx,
	req domain.Request,
	criteria *domain.RequestAcceptanceCriteria,
	outcomes []domain.AcceptanceCheckOutcome,
	candidateRev string,
	opts progressReadOpts,
) (domain.RequestProgressSummary, error) {
	if !req.HasSupportedProtocol() {
		checksTotal := 0
		if criteria != nil {
			checksTotal = len(criteria.Checks)
		}
		return domain.BuildRequestProgressSummary(domain.RequestProgressInput{
			State:                 req.State,
			HasResult:             req.Result != nil && validRevision(req.Result.Revision),
			Blocked:               true,
			CheckAdmissionBlocked: true,
			ChecksTotal:           checksTotal,
			CheckOutcomes:         outcomes,
			ReviewRequired:        req.ReviewRequired,
			ReviewSatisfied:       false,
		}), nil
	}
	cardsByID, err := loadRequestCardsMapTx(ctx, tx, req.ID)
	if err != nil {
		return domain.RequestProgressSummary{}, err
	}
	totalCards := len(cardsByID)
	acceptedCards, reworkCards, reverifyCards, pendingConsultation := summarizeProgressCardCounts(req, cardsByID)

	blocked, checkAdmissionBlocked, activeChecks, err := requestProgressBlockersTx(ctx, tx, req, opts.CallerClaim)
	if err != nil {
		return domain.RequestProgressSummary{}, err
	}
	if req.UsesTaskResult() {
		return buildTaskResultRequestProgressTx(ctx, tx, req, cardsByID, criteria, outcomes, opts, blocked, checkAdmissionBlocked, activeChecks, reworkCards, reverifyCards, pendingConsultation)
	}
	reviewSatisfied, err := resolveProgressReviewSatisfiedTx(ctx, tx, req, candidateRev, opts.CandidateInvalid)
	if err != nil {
		return domain.RequestProgressSummary{}, err
	}
	checksTotal, verifierUnavailReason := progressCriteriaPolicySummary(criteria, opts.AcceptancePolicy, outcomes)
	return domain.BuildRequestProgressSummary(domain.RequestProgressInput{
		State:                     req.State,
		HasResult:                 req.Result != nil && (validRevision(req.Result.Revision) || req.UsesTaskResult()),
		Blocked:                   blocked || opts.CandidateInvalid,
		CheckAdmissionBlocked:     checkAdmissionBlocked || opts.CandidateInvalid,
		TotalCards:                totalCards,
		AcceptedCards:             acceptedCards,
		ReworkCards:               reworkCards,
		ReverifyCards:             reverifyCards,
		PendingConsultationCards:  pendingConsultation,
		HasCandidateRevision:      candidateRev != "",
		ActiveChecksRunning:       activeChecks,
		VerifierUnavailableReason: verifierUnavailReason,
		ChecksTotal:               checksTotal,
		CheckOutcomes:             outcomes,
		ReviewRequired:            req.ReviewRequired,
		ReviewSatisfied:           reviewSatisfied,
	}), nil
}

func progressCriteriaPolicySummary(criteria *domain.RequestAcceptanceCriteria, policy *AcceptanceCheckPolicy, outcomes []domain.AcceptanceCheckOutcome) (int, string) {
	if criteria == nil {
		return 0, ""
	}
	n := len(criteria.Checks)
	if n == 0 || policy == nil {
		return n, ""
	}
	var waived map[string]domain.AcceptanceCheckWaiver
	for _, o := range outcomes {
		if o.Status == "waived" {
			if waived == nil {
				waived = make(map[string]domain.AcceptanceCheckWaiver)
			}
			waived[o.CheckID] = domain.AcceptanceCheckWaiver{CheckID: o.CheckID}
		}
	}
	if err := validateRunChecksPolicy(criteria, policy, waived); err != nil {
		return n, err.Error()
	}
	return n, ""
}

func resolveProgressReviewSatisfiedTx(ctx context.Context, tx *sql.Tx, req domain.Request, candidateRev string, candidateInvalid bool) (bool, error) {
	if !req.ReviewRequired || candidateInvalid {
		return false, nil
	}
	return latestReviewSatisfiedTx(ctx, tx, req, candidateRev)
}

func requestHasActiveCardChecksTx(ctx context.Context, tx *sql.Tx, requestID string) (bool, error) {
	hasCardAcc, err := hasTable(ctx, tx, "card_acceptance_runs")
	if err != nil || !hasCardAcc {
		return false, err
	}
	var active bool
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(
 SELECT 1 FROM card_acceptance_runs
 WHERE request_id=? AND state IN ('queued','running') AND superseded_by=''
)`, requestID).Scan(&active)
	return active, err
}

func requestHasActiveReviewsTx(ctx context.Context, tx *sql.Tx, requestID string) (bool, error) {
	hasReviews, err := hasTable(ctx, tx, "request_reviews")
	if err != nil || !hasReviews {
		return false, err
	}
	var active bool
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(
 SELECT 1 FROM request_reviews
 WHERE request_id=? AND state IN ('pending','running')
)`, requestID).Scan(&active)
	return active, err
}

func requestHasAnyActiveChecksTx(ctx context.Context, tx *sql.Tx, rt requestTx, req domain.Request) (bool, error) {
	active, err := rt.hasActiveAcceptanceChecks()
	if err != nil || active || !req.UsesTaskResult() {
		return active, err
	}
	return requestHasActiveCardChecksTx(ctx, tx, req.ID)
}

func requestProgressBlockersTx(ctx context.Context, tx *sql.Tx, req domain.Request, callerClaim string) (blocked, checkAdmissionBlocked, activeChecks bool, err error) {
	rt := requestTx{ctx: ctx, tx: tx, RequestTarget: RequestTarget{RequestID: req.ID}, request: req}
	reqBlocked, err := rt.isRequestBlocked()
	if err != nil {
		return false, false, false, err
	}
	var openDecision bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM request_decisions WHERE request_id=? AND json_extract(record,'$.choice')='')", req.ID).Scan(&openDecision); err != nil {
		return false, false, false, err
	}
	activeDev, blockedDev, coordBlockedNonCheck, err := requestACPProgressBlockersTx(ctx, tx, req, callerClaim)
	if err != nil {
		return false, false, false, err
	}
	activeReview, err := requestHasActiveReviewsTx(ctx, tx, req.ID)
	if err != nil {
		return false, false, false, err
	}
	activeChecks, err = requestHasAnyActiveChecksTx(ctx, tx, rt, req)
	if err != nil {
		return false, false, false, err
	}
	activeTechOp, err := hasActiveTechOpTx(ctx, tx, req.ID)
	if err != nil {
		return false, false, false, err
	}
	planBlocked := req.PlanApprovalPending()
	blocked = reqBlocked || openDecision || planBlocked || activeTechOp || (req.UsesReviewFlow() && activeDev)
	checkAdmissionBlocked = openDecision || planBlocked || activeDev || blockedDev || coordBlockedNonCheck || activeReview || activeTechOp
	return blocked, checkAdmissionBlocked, activeChecks, nil
}

func requestACPProgressBlockersTx(ctx context.Context, tx *sql.Tx, req domain.Request, callerClaim string) (activeDev, blockedDev, coordBlockedNonCheck bool, err error) {
	hasACP, err := hasTable(ctx, tx, "acp_assignments")
	if err != nil || !hasACP {
		return false, false, false, err
	}
	// Match requireReviewFlowCloseReady (card_review.go): a claimed ACP
	// coordinator must also yield when an idle developer has directed=1.
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(
 SELECT 1 FROM acp_assignments
 WHERE request_id=? AND participant!='coordinator'
  AND (phase IN ('setup','running') OR (? AND directed=1))
)`, req.ID, req.UsesReviewFlow() && callerClaim != "").Scan(&activeDev); err != nil {
		return false, false, false, err
	}
	if !req.UsesReviewFlow() {
		return activeDev, false, false, nil
	}
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(
 SELECT 1 FROM acp_assignments
 WHERE request_id=? AND participant!='coordinator' AND phase='blocked'
)`, req.ID).Scan(&blockedDev); err != nil {
		return false, false, false, err
	}
	var coordPhase string
	cErr := tx.QueryRowContext(ctx, `SELECT phase FROM acp_assignments
 WHERE request_id=? AND participant=?`, req.ID, domain.Coordinator).Scan(&coordPhase)
	if cErr != nil && !errors.Is(cErr, sql.ErrNoRows) {
		return false, false, false, cErr
	}
	if coordPhase == "blocked" {
		_, isCheckBlock, bErr := latestCoordinatorBlockIsAcceptanceCheckTx(ctx, tx, req.ID)
		if bErr != nil {
			return false, false, false, bErr
		}
		coordBlockedNonCheck = !isCheckBlock
	}
	return activeDev, blockedDev, coordBlockedNonCheck, nil
}

func loadRequestCardsMapTx(ctx context.Context, tx *sql.Tx, requestID string) (map[string]domain.RequestCard, error) {
	rows, err := tx.QueryContext(ctx, "SELECT record FROM request_cards WHERE request_id=?", requestID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := make(map[string]domain.RequestCard)
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var c domain.RequestCard
		if err := json.Unmarshal(raw, &c); err != nil {
			return nil, err
		}
		out[c.ID] = c
	}
	return out, rows.Err()
}

func latestReviewSatisfiedTx(ctx context.Context, tx *sql.Tx, req domain.Request, candidateRev string) (bool, error) {
	if req.State == "done" && req.Result != nil {
		return true, nil
	}
	hasReviews, err := hasTable(ctx, tx, "request_reviews")
	if err != nil || !hasReviews {
		return false, err
	}
	ws, hasWS, err := loadRequestWorkspace(ctx, tx, req.ID)
	if err != nil || !hasWS {
		return false, err
	}
	cards, _, ready, err := loadReadyCandidateCardsTx(ctx, tx, req.ID, req.ProtocolVersion)
	if err != nil || !ready || len(cards) == 0 {
		return false, err
	}
	var raw []byte
	err = tx.QueryRowContext(ctx, "SELECT record FROM request_reviews WHERE request_id=? ORDER BY rowid DESC LIMIT 1", req.ID).Scan(&raw)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var rev domain.RequestReview
	if err := json.Unmarshal(raw, &rev); err != nil {
		return false, err
	}
	baseOK, err := reviewBaseMatchesWorkspaceOrChainTx(ctx, tx, req.ID, ws, hasWS, rev.BaseRevision)
	if err != nil || !baseOK {
		return false, err
	}
	if rev.State != domain.RequestReviewPassed || !slices.Equal(rev.Cards, cards) {
		return false, nil
	}
	if candidateRev != "" && rev.HeadRevision != candidateRev {
		return false, nil
	}
	return validRevision(rev.HeadRevision), nil
}
