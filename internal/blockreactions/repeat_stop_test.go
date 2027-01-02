package blockreactions

import (
	"strings"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

// Observable failure: an MVP repeat-stop block reaction must be classified as
// review_repeat_stopped (NOT review_error), produce an advisory-only technical
// recommendation with remaining rounds and strategies, and explicitly state it
// does not grant scope/product/budget approval or auto-clear the stop.
func TestAnalyzeReviewBlockRepeatStoppedAdvisoryContract(t *testing.T) {
	reqID := uuid.NewV4().String()
	cardID := uuid.NewV4().String()
	rvID := uuid.NewV4().String()
	priorID := uuid.NewV4().String()
	stopID := uuid.NewV4().String()

	rec := analyzeReviewBlock(
		domain.BlockReaction{
			ID:          uuid.NewV4().String(),
			RequestID:   reqID,
			BlockSource: domain.RequestBlockSourceReview,
			ReviewID:    rvID,
		},
		domain.BlockReactionContext{
			RequestID:   reqID,
			ProjectID:   uuid.NewV4().String(),
			BlockSource: domain.RequestBlockSourceReview,
			CauseCode:   domain.BlockCauseReviewRepeatStopped,
			Review: &domain.BlockReactionReviewContext{
				ReviewID:              rvID,
				CardID:                cardID,
				Round:                 2,
				Cycle:                 2,
				TotalRounds:           2,
				State:                 string(domain.RequestReviewFailed),
				RoundLimitReached:     false,
				BaseRevision:          strings.Repeat("a", 40),
				HeadRevision:          strings.Repeat("2", 40),
				PriorHeadRevision:     strings.Repeat("1", 40),
				GatePassed:            false,
				GatingCount:           2,
				FindingsCount:         2,
				FindingSeverityCounts: map[string]int{"major": 2},
				RepeatStopActive:      true,
				RepeatStopID:          stopID,
				PriorReviewID:         priorID,
				ResultVersion:         2,
				PriorResultVersion:    1,
				RepeatProofBasis:      domain.RepeatProofBasisCriterionMechanismEffect,
				RemainingRounds:       3,
				EffectiveMaxRounds:    5,
				BudgetRemaining:       true,
				MatchedFindingsCount:  1,
				CauseGroupsCount:      1,
				StrategyOptions:       []string{domain.RepeatClearStrategyReworkNewApproach, domain.RepeatClearStrategyNarrowToManualFallback},
			},
		},
	)
	if !rec.AdvisoryOnly || rec.Classification != domain.BlockCauseReviewRepeatStopped ||
		rec.RecommendedAction != domain.BlockActionInspectReviewFindings {
		t.Fatalf("unexpected repeat-stop recommendation header: %+v", rec)
	}
	if err := domain.NormalizeAndValidateBlockRecommendation(&rec); err != nil {
		t.Fatalf("repeat-stop recommendation failed validation: %v", err)
	}
	for _, want := range []string{"remaining_rounds=3/5", domain.RepeatProofBasisCriterionMechanismEffect, "does NOT approve scope/product changes", "review-repeat-clear"} {
		if !strings.Contains(rec.CauseSummary+" "+rec.ActionSummary, want) {
			t.Fatalf("repeat-stop recommendation missing %q:\ncause=%s\naction=%s", want, rec.CauseSummary, rec.ActionSummary)
		}
	}
}
