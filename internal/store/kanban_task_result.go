package store

import (
	"context"
	"database/sql"
	"encoding/json"

	"github.com/lllypuk/artel/internal/domain"
)

func loadKanbanTaskResultEnrichChunkTx(
	ctx context.Context,
	tx *sql.Tx,
	chunk []string,
	reqsByID map[string]domain.Request,
	projectMaxRounds map[string]int,
	e *kanbanReqEnrich,
) error {
	var trReqIDs []string
	for _, rid := range chunk {
		if req, ok := reqsByID[rid]; ok && req.UsesTaskResult() {
			trReqIDs = append(trReqIDs, rid)
		}
	}
	if len(trReqIDs) == 0 {
		return nil
	}
	for _, rid := range trReqIDs {
		req := reqsByID[rid]
		tp, err := computeRequestTaskProgressTx(ctx, tx, rid)
		if err != nil {
			return err
		}
		e.taskProgress[rid] = tp
		states, err := loadCardResultStatesByRequestTx(ctx, tx, rid)
		if err != nil {
			return err
		}
		for cid, st := range states {
			e.cardResultStates[cid] = st
		}
		if err := loadKanbanCardReviewsAndChecksForReqTx(ctx, tx, req, projectMaxRounds, e); err != nil {
			return err
		}
	}
	return nil
}

func loadKanbanCardReviewsMapTx(ctx context.Context, tx *sql.Tx, requestID string) (map[string][]domain.CardReview, bool, error) {
	hasCardRev, err := hasTable(ctx, tx, "card_reviews")
	if err != nil || !hasCardRev {
		return nil, false, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT card_id, record FROM card_reviews WHERE request_id=? ORDER BY card_id, round ASC`, requestID)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = rows.Close() }()
	byCard := make(map[string][]domain.CardReview)
	for rows.Next() {
		var cid string
		var raw []byte
		if err := rows.Scan(&cid, &raw); err != nil {
			return nil, false, err
		}
		var rv domain.CardReview
		if err := json.Unmarshal(raw, &rv); err != nil {
			return nil, false, err
		}
		byCard[cid] = append(byCard[cid], rv)
	}
	return byCard, true, rows.Err()
}

func loadKanbanActiveCardChecksTx(ctx context.Context, tx *sql.Tx, requestID string, dst map[string]bool) error {
	hasCardChk, err := hasTable(ctx, tx, "card_acceptance_runs")
	if err != nil || !hasCardChk {
		return err
	}
	cRows, err := tx.QueryContext(ctx, `SELECT DISTINCT card_id FROM card_acceptance_runs
 WHERE request_id=? AND state IN ('queued','running') AND superseded_by=''`, requestID)
	if err != nil {
		return err
	}
	defer func() { _ = cRows.Close() }()
	for cRows.Next() {
		var cid string
		if err := cRows.Scan(&cid); err != nil {
			return err
		}
		dst[cid] = true
	}
	return cRows.Err()
}

func loadKanbanCardReviewsAndChecksForReqTx(
	ctx context.Context,
	tx *sql.Tx,
	req domain.Request,
	projectMaxRounds map[string]int,
	e *kanbanReqEnrich,
) error {
	byCard, ok, err := loadKanbanCardReviewsMapTx(ctx, tx, req.ID)
	if err != nil || !ok {
		return err
	}
	if err := loadKanbanActiveCardChecksTx(ctx, tx, req.ID, e.cardActiveChecks); err != nil {
		return err
	}
	var policy *ReviewPolicy
	if mr := projectMaxRounds[req.ProjectID]; mr > 0 {
		policy = &ReviewPolicy{MaxRounds: mr}
	}
	for cid, card := range e.cards[req.ID] {
		history := byCard[cid]
		if len(history) > 0 {
			latest := history[len(history)-1]
			ov := cardReviewToOverview(latest)
			e.cardLatestRev[cid] = &ov
			if latest.State == domain.RequestReviewPending || latest.State == domain.RequestReviewRunning {
				ovCopy := ov
				e.cardActiveRev[cid] = &ovCopy
			}
		}
		if !domain.IsRequestClosed(req.State) {
			var latestResVer int64
			if st, hasSt := e.cardResultStates[cid]; hasSt {
				latestResVer = st.LatestResultVersion
			}
			sum, bErr := buildKanbanCardReviewBudgetSummaryTx(ctx, tx, req, cid, card, latestResVer, history, policy)
			if bErr != nil {
				return bErr
			}
			if sum != nil {
				e.cardReviewBudget[cid] = sum
			}
		}
	}
	return nil
}

func cardReviewToOverview(rv domain.CardReview) OverviewReview {
	return OverviewReview{
		ID:          rv.ID,
		Round:       rv.Round,
		Profile:     rv.Profile,
		State:       rv.State,
		Revision:    rv.HeadRevision,
		GatingCount: rv.GatingCount,
		StopReason:  rv.StopReason,
		CreatedAt:   rv.CreatedAt,
		StartedAt:   rv.StartedAt,
		FinishedAt:  rv.FinishedAt,
	}
}

func buildKanbanCardReviewBudgetSummaryTx(
	ctx context.Context,
	tx *sql.Tx,
	req domain.Request,
	cardID string,
	card ovCardInfo,
	latestResVersion int64,
	history []domain.CardReview,
	policy *ReviewPolicy,
) (*domain.KanbanReviewBudgetSummary, error) {
	candRounds, err := countCardConsumedCandidateReviewRoundsTx(ctx, tx, req.ID, cardID)
	if err != nil {
		return nil, err
	}
	grants, err := loadCardReviewGrantsTx(ctx, tx, cardID)
	if err != nil {
		return nil, err
	}
	grantedExtra := 0
	for _, g := range grants {
		grantedExtra += g.ExtraRounds
	}
	baseMax := resolveCardBudgetBaseMaxRoundsTx(history, policy, grantedExtra)
	effectiveMax := min(baseMax+grantedExtra, domain.MaxEffectiveReviewMaxRounds)
	consumed := len(history) + candRounds
	pause, err := loadActiveCardReviewPauseTx(ctx, tx, cardID)
	if err != nil {
		return nil, err
	}
	repeatStop, err := loadActiveCardReviewRepeatStopTx(ctx, tx, cardID)
	if err != nil {
		return nil, err
	}
	cardReviewRequired := req.ReviewRequired && (card.deliverableKind == "" || card.deliverableKind == domain.DeliverableKindGit)
	if !cardReviewRequired && consumed == 0 && grantedExtra == 0 && pause == nil && repeatStop == nil {
		return nil, nil
	}
	passedCurrent := latestResVersion > 0 &&
		card.revision != "" &&
		card.reviewStatus != domain.CardReviewStatusReworkRequested &&
		card.reviewStatus != domain.CardReviewStatusReverifyRequired &&
		latestReviewPassedForCandidate(history, latestResVersion, card.revision)
	sum := &domain.KanbanReviewBudgetSummary{
		ReviewRequired:         &cardReviewRequired,
		ConsumedRounds:         consumed,
		EffectiveMaxRounds:     effectiveMax,
		OwnerGrantsRemaining:   max(0, domain.MaxOwnerReviewExtraRounds-grantedExtra),
		Exhausted:              consumed >= effectiveMax,
		CurrentCandidatePassed: &passedCurrent,
	}
	if pause != nil {
		sum.PauseMode = pause.Mode
		sum.PausedReviewID = pause.ReviewID
	}
	if repeatStop != nil {
		sum.RepeatStopActive = true
		sum.RepeatStopID = repeatStop.StopID
		sum.RepeatStopCause = repeatStop.CauseSummary
	}
	return sum, nil
}
