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
	acceptedCards := 0
	reworkCards := 0
	reverifyCards := 0
	pendingConsultation := 0
	memo := make(map[string]bool, totalCards)
	visiting := make(map[string]bool, totalCards)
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
			if cardAcceptanceValid(id, cardsByID, memo, visiting) {
				acceptedCards++
			}
		case c.State == "done":
			acceptedCards++
		}
	}

	blocked, checkAdmissionBlocked, activeChecks, err := requestProgressBlockersTx(ctx, tx, req, opts.CallerClaim)
	if err != nil {
		return domain.RequestProgressSummary{}, err
	}
	reviewSatisfied, err := resolveProgressReviewSatisfiedTx(ctx, tx, req, candidateRev, opts.CandidateInvalid)
	if err != nil {
		return domain.RequestProgressSummary{}, err
	}
	checksTotal, verifierUnavailReason := progressCriteriaPolicySummary(criteria, opts.AcceptancePolicy, outcomes)
	return domain.BuildRequestProgressSummary(domain.RequestProgressInput{
		State:                     req.State,
		HasResult:                 req.Result != nil && validRevision(req.Result.Revision),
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
	var activeReview bool
	if hasReviews, hErr := hasTable(ctx, tx, "request_reviews"); hErr != nil {
		return false, false, false, hErr
	} else if hasReviews {
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(
 SELECT 1 FROM request_reviews
 WHERE request_id=? AND state IN ('pending','running')
)`, req.ID).Scan(&activeReview); err != nil {
			return false, false, false, err
		}
	}
	activeChecks, err = rt.hasActiveAcceptanceChecks()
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
