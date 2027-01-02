package store

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"

	"github.com/lllypuk/artel/internal/domain"
)

const (
	maxReviewContractPriorRounds   = 5
	maxReviewContractPriorFindings = 20
)

func loadCardShortIDTx(ctx context.Context, tx *sql.Tx, cardID string) (int64, error) {
	hasTbl, err := hasTable(ctx, tx, "request_numbers")
	if err != nil || !hasTbl {
		return 0, err
	}
	hasCardCol, err := hasColumn(ctx, tx, "request_numbers", "card_id")
	if err != nil || !hasCardCol {
		return 0, err
	}
	var shortID int64
	err = tx.QueryRowContext(ctx, `SELECT short_id FROM request_numbers WHERE card_id=?`, cardID).Scan(&shortID)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return shortID, err
}

func cloneTaskSpec(in *domain.TaskSpec) *domain.TaskSpec {
	if in == nil {
		return nil
	}
	cp := *in
	return &cp
}

func loadReviewContractChecksTx(
	ctx context.Context,
	tx *sql.Tx,
	requestID, cardID string,
	resultVersion int64,
	headRevision string,
) ([]domain.ReviewContractCheckFact, error) {
	runs, err := loadCardAcceptanceRunsTx(ctx, tx, requestID, cardID)
	if err != nil || len(runs) == 0 {
		return nil, err
	}
	latestByCheck := make(map[string]domain.CardAcceptanceRun)
	for _, run := range runs {
		if run.SupersededBy != "" {
			continue
		}
		if resultVersion > 0 {
			if run.ResultVersion != resultVersion {
				continue
			}
		} else if headRevision != "" && run.Revision != headRevision {
			continue
		}
		prev, exists := latestByCheck[run.CheckID]
		if !exists || run.Attempt > prev.Attempt {
			latestByCheck[run.CheckID] = run
		}
	}
	if len(latestByCheck) == 0 {
		return nil, nil
	}
	keys := make([]string, 0, len(latestByCheck))
	for k := range latestByCheck {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	out := make([]domain.ReviewContractCheckFact, 0, len(keys))
	for _, k := range keys {
		run := latestByCheck[k]
		var exitCode *int
		if run.ExitCode != nil {
			ec := *run.ExitCode
			exitCode = &ec
		}
		out = append(out, domain.ReviewContractCheckFact{
			CheckID:         run.CheckID,
			VerifierProfile: run.VerifierProfile,
			State:           run.State,
			Attempt:         run.Attempt,
			ExitCode:        exitCode,
			Summary:         run.Summary,
			Revision:        run.Revision,
		})
	}
	return out, nil
}

func loadReviewContractPriorRoundsTx(
	ctx context.Context,
	tx *sql.Tx,
	requestID, cardID, excludeReviewID string,
) ([]domain.ReviewContractPriorRound, error) {
	reviews, err := loadCardVerifiedReviewTimelineTx(ctx, tx, requestID, cardID, excludeReviewID)
	if err != nil || len(reviews) == 0 {
		return nil, err
	}
	var terminal []domain.CardReview
	for _, rv := range reviews {
		if rv.ID == excludeReviewID {
			continue
		}
		if rv.State == domain.RequestReviewPending || rv.State == domain.RequestReviewRunning {
			continue
		}
		terminal = append(terminal, rv)
	}
	if len(terminal) == 0 {
		return nil, nil
	}
	if len(terminal) > maxReviewContractPriorRounds {
		terminal = terminal[len(terminal)-maxReviewContractPriorRounds:]
	}
	out := make([]domain.ReviewContractPriorRound, 0, len(terminal))
	for _, rv := range terminal {
		pr := domain.ReviewContractPriorRound{
			ReviewID:      rv.ID,
			Round:         rv.Round,
			ResultVersion: rv.ResultVersion,
			HeadRevision:  rv.HeadRevision,
			State:         rv.State,
			GatingCount:   rv.GatingCount,
		}
		for _, f := range rv.Findings {
			if f.Severity != "critical" && f.Severity != "major" {
				continue
			}
			if len(pr.Findings) >= maxReviewContractPriorFindings {
				break
			}
			ev := domain.ExtractFindingCauseEvidence(f)
			pr.Findings = append(pr.Findings, domain.ReviewContractPriorFinding{
				ID:                 strings.TrimSpace(f.ID),
				File:               strings.TrimSpace(f.File),
				Severity:           f.Severity,
				Title:              strings.TrimSpace(f.Title),
				CauseKey:           strings.TrimSpace(f.CauseKey),
				FingerprintVersion: strings.TrimSpace(f.FingerprintVersion),
				Criterion:          ev.Criterion,
				Mechanism:          ev.Mechanism,
				Effect:             ev.Effect,
				ControlCase:        ev.ControlCase,
				Counterexample:     ev.Counterexample,
			})
		}
		out = append(out, pr)
	}
	return out, nil
}

func loadMatchedCardResultForContractTx(
	ctx context.Context,
	tx *sql.Tx,
	requestID, cardID string,
	resultVersion int64,
	headRevision string,
) (domain.CardResult, bool, error) {
	if resultVersion > 0 {
		return loadCardResultByVersionTx(ctx, tx, requestID, cardID, resultVersion)
	}
	latest, ok, err := loadLatestCardResultTx(ctx, tx, requestID, cardID)
	if err != nil || !ok {
		return domain.CardResult{}, false, err
	}
	if headRevision != "" && latest.HeadRevision != headRevision {
		return domain.CardResult{}, false, nil
	}
	return latest, true, nil
}

func resolveReviewContractRequiredTx(ctx context.Context, tx *sql.Tx, req domain.Request) bool {
	if req.ReviewRequired {
		return true
	}
	var sqlRequired int
	if err := tx.QueryRowContext(ctx, `SELECT review_required FROM work_requests WHERE id=?`, req.ID).Scan(&sqlRequired); err == nil && sqlRequired != 0 {
		return true
	}
	var mode string
	return tx.QueryRowContext(ctx, `SELECT review_mode FROM projects WHERE id=?`, req.ProjectID).Scan(&mode) == nil &&
		domain.ReviewMode(mode) == domain.ReviewModeRevmux
}

// buildCardReviewContractTx assembles the authoritative server-persisted task
// contract for one task_result_v1 card version, shared by both card_reviews
// and candidate_review tech-op execution paths.
func buildCardReviewContractTx(
	ctx context.Context,
	tx *sql.Tx,
	req domain.Request,
	cardID string,
	resultVersion int64,
	cardVersion int64,
	headRevision string,
	excludeReviewID string,
) (*domain.ReviewTaskContract, error) {
	if !req.UsesTaskResult() || cardID == "" {
		return nil, nil
	}
	card, err := requestRecord[domain.RequestCard](tx.QueryRowContext(ctx,
		`SELECT record FROM request_cards WHERE request_id=? AND id=?`, req.ID, cardID))
	if err != nil {
		return nil, err
	}
	shortID, err := loadCardShortIDTx(ctx, tx, cardID)
	if err != nil {
		return nil, err
	}
	matchedResult, hasResult, err := loadMatchedCardResultForContractTx(ctx, tx, req.ID, cardID, resultVersion, headRevision)
	if err != nil {
		return nil, err
	}
	contract := &domain.ReviewTaskContract{
		ReviewPolicy:    req.EffectiveReviewPolicy(),
		ReviewRequired:  resolveReviewContractRequiredTx(ctx, tx, req),
		CardID:          card.ID,
		CardShortID:     shortID,
		CardTitle:       card.Title,
		CardVersion:     card.Version,
		DeliverableKind: card.Spec.EffectiveDeliverableKind(),
		DeliveryTarget:  card.Spec.EffectiveDeliveryTarget(),
		Spec:            cloneTaskSpec(card.Spec),
	}
	if cardVersion > 0 {
		contract.CardVersion = cardVersion
	}
	populateReviewContractResultFactsTx(ctx, tx, req.ID, card, matchedResult, hasResult, contract)

	checks, err := loadReviewContractChecksTx(ctx, tx, req.ID, cardID, contract.ResultVersion, headRevision)
	if err != nil {
		return nil, err
	}
	contract.VerifiedChecks = checks

	priorRounds, err := loadReviewContractPriorRoundsTx(ctx, tx, req.ID, cardID, excludeReviewID)
	if err != nil {
		return nil, err
	}
	contract.PriorRounds = priorRounds
	return contract, nil
}

func populateReviewContractResultFactsTx(
	ctx context.Context,
	tx *sql.Tx,
	requestID string,
	card domain.RequestCard,
	matchedResult domain.CardResult,
	hasResult bool,
	contract *domain.ReviewTaskContract,
) {
	if hasResult {
		contract.ResultVersion = matchedResult.ResultVersion
		contract.ResultCardVersion = matchedResult.CardVersion
		contract.BaseRevision = matchedResult.BaseRevision
		contract.DeliverableKind = matchedResult.DeliverableKind
		contract.DeliveryTarget = matchedResult.DeliveryTarget
		contract.ResultSummary = matchedResult.Summary
		contract.ResultEvidence = matchedResult.Evidence
		if len(matchedResult.Dependencies) > 0 {
			contract.Dependencies = slices.Clone(matchedResult.Dependencies)
		}
	} else if len(card.DependsOn) > 0 {
		if deps, dErr := snapshotAcceptedDependencyResultsTx(ctx, tx, requestID, card.DependsOn); dErr == nil && len(deps) > 0 {
			contract.Dependencies = deps
		}
	}
	if contract.BaseRevision == "" {
		if ws, ok, wsErr := loadCardWorkspace(ctx, tx, card.ID); wsErr == nil && ok {
			contract.BaseRevision = ws.BaseRevision
		}
	}
}
