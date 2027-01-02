package store

import (
	"context"
	"database/sql"
	"strings"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

type normalizedCauseLinkIdentifiers struct {
	normCrit string
	normMech string
	normEff  string
}

func validateCauseLinkIdentifiers(link *domain.CardReworkCauseLink) (normalizedCauseLinkIdentifiers, error) {
	if err := link.Validate(); err != nil {
		return normalizedCauseLinkIdentifiers{}, err
	}
	if !observerUUID(link.PriorReviewID) {
		return normalizedCauseLinkIdentifiers{}, domain.Invalid("cause_link.prior_review_id must be a canonical UUID")
	}
	normCrit, okCrit := domain.NormalizeCauseIdentifier(link.Criterion)
	normMech, okMech := domain.NormalizeCauseIdentifier(link.Mechanism)
	if !okCrit || !okMech {
		return normalizedCauseLinkIdentifiers{}, domain.Invalid("cause_link criterion and mechanism must be concrete non-generic identifiers")
	}
	normEff := ""
	if strings.TrimSpace(link.Effect) != "" {
		var okEff bool
		normEff, okEff = domain.NormalizeCauseIdentifier(link.Effect)
		if !okEff {
			return normalizedCauseLinkIdentifiers{}, domain.Invalid("cause_link effect must be a concrete non-generic identifier when provided")
		}
	}
	return normalizedCauseLinkIdentifiers{normCrit: normCrit, normMech: normMech, normEff: normEff}, nil
}

func findLatestFailedCardReviewForLinkTx(ctx context.Context, tx *sql.Tx, requestID, cardID string) (*domain.CardReview, error) {
	timeline, err := loadCardVerifiedReviewTimelineTx(ctx, tx, requestID, cardID, "")
	if err != nil {
		return nil, err
	}
	for i := len(timeline) - 1; i >= 0; i-- {
		rv := timeline[i]
		if rv.State == domain.RequestReviewPassed {
			return nil, nil
		}
		if rv.State == domain.RequestReviewFailed {
			cp := rv
			return &cp, nil
		}
	}
	return nil, nil
}

func verifyCauseLinkAgainstPriorFinding(
	latestFailed *domain.CardReview,
	priorFindingID string,
	ids normalizedCauseLinkIdentifiers,
) error {
	var matched []domain.RequestReviewFinding
	for _, f := range latestFailed.Findings {
		if (f.Severity == "critical" || f.Severity == "major") && strings.TrimSpace(f.ID) == priorFindingID {
			matched = append(matched, f)
		}
	}
	if len(matched) == 0 {
		return domain.Conflict("cause_link.prior_finding_id not found among gating findings of prior_review_id")
	}
	if len(matched) > 1 {
		return domain.Conflict("cause_link.prior_finding_id is not unique in prior_review_id")
	}
	ev := domain.ExtractFindingCauseEvidence(matched[0])
	if ev.Ambiguous {
		return domain.Conflict("cause_link prior finding has conflicting structured cause labels")
	}
	if pfCrit, ok := domain.NormalizeCauseIdentifier(ev.Criterion); ok && pfCrit != ids.normCrit {
		return domain.Conflict("cause_link.criterion contradicts prior finding structured criterion")
	}
	if pfMech, ok := domain.NormalizeCauseIdentifier(ev.Mechanism); ok && pfMech != ids.normMech {
		return domain.Conflict("cause_link.mechanism contradicts prior finding structured mechanism")
	}
	if ids.normEff != "" {
		if pfEff, ok := domain.NormalizeCauseIdentifier(ev.Effect); ok && pfEff != ids.normEff {
			return domain.Conflict("cause_link.effect contradicts prior finding structured effect")
		}
	}
	return nil
}

func validateCoordinatorReworkCauseLinkTx(
	ctx context.Context,
	tx *sql.Tx,
	req domain.Request,
	actor string,
	cardID string,
	reviewAction string,
	link *domain.CardReworkCauseLink,
) (*domain.CardReworkCauseLink, error) {
	if link == nil {
		return nil, nil
	}
	if !req.UsesTaskResult() || actor != domain.Coordinator || reviewAction != domain.CardReviewActionRework {
		return nil, domain.Invalid("cause_link is only allowed on coordinator rework in task_result_v1")
	}
	ids, err := validateCauseLinkIdentifiers(link)
	if err != nil {
		return nil, err
	}
	latestFailed, err := findLatestFailedCardReviewForLinkTx(ctx, tx, req.ID, cardID)
	if err != nil {
		return nil, err
	}
	if latestFailed == nil || latestFailed.ID != link.PriorReviewID {
		return nil, domain.Conflict("cause_link.prior_review_id must match the card's latest verified failed review round")
	}
	priorFindingID := strings.TrimSpace(link.PriorFindingID)
	if err := verifyCauseLinkAgainstPriorFinding(latestFailed, priorFindingID, ids); err != nil {
		return nil, err
	}
	cleaned := *link
	cleaned.PriorFindingID = priorFindingID
	cleaned.Criterion = strings.TrimSpace(cleaned.Criterion)
	cleaned.Mechanism = strings.TrimSpace(cleaned.Mechanism)
	cleaned.Effect = strings.TrimSpace(cleaned.Effect)
	return &cleaned, nil
}

func insertCardReworkCauseLinkTx(
	ctx context.Context,
	tx *sql.Tx,
	requestID, cardID string,
	reworkCardVersion int64,
	link *domain.CardReworkCauseLink,
	now string,
) error {
	if link == nil {
		return nil
	}
	hasTbl, err := hasTable(ctx, tx, "card_rework_cause_links")
	if err != nil || !hasTbl {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO card_rework_cause_links(
 id,request_id,card_id,rework_card_version,prior_review_id,prior_finding_id,criterion,mechanism,effect,created_at
) VALUES(?,?,?,?,?,?,?,?,?,?)`,
		uuid.NewV4().String(), requestID, cardID, reworkCardVersion,
		link.PriorReviewID, link.PriorFindingID, link.Criterion, link.Mechanism, link.Effect, now,
	)
	return err
}

func loadCardReworkCauseLinksTx(
	ctx context.Context,
	tx *sql.Tx,
	requestID, cardID string,
	maxCardVersion int64,
) ([]domain.CardReworkCauseLink, error) {
	hasTbl, err := hasTable(ctx, tx, "card_rework_cause_links")
	if err != nil || !hasTbl {
		return nil, err
	}
	query := `SELECT prior_review_id,prior_finding_id,criterion,mechanism,effect,rework_card_version,created_at
 FROM card_rework_cause_links
 WHERE request_id=? AND card_id=?`
	args := []any{requestID, cardID}
	if maxCardVersion > 0 {
		query += ` AND rework_card_version<=?`
		args = append(args, maxCardVersion)
	}
	query += ` ORDER BY rework_card_version DESC, rowid DESC`
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []domain.CardReworkCauseLink
	for rows.Next() {
		var l domain.CardReworkCauseLink
		if err := rows.Scan(&l.PriorReviewID, &l.PriorFindingID, &l.Criterion, &l.Mechanism, &l.Effect, &l.CardVersion, &l.LinkedAt); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}
