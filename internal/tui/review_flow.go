package tui

import (
	"slices"

	"github.com/lllypuk/artel/internal/domain"
)

// cardAcceptanceValid reports whether cardID holds a structurally valid
// intermediate acceptance in review_flow_v1 whose transitive dependencies are
// also validly accepted at the exact pinned version and revision.
// This mirrors internal/store/card_review.go:cardAcceptanceValid.
func cardAcceptanceValid(cardID string, cards map[string]domain.RequestCard, memo, visiting map[string]bool) bool {
	if valid, ok := memo[cardID]; ok {
		return valid
	}
	if visiting[cardID] {
		return false
	}
	c, ok := cards[cardID]
	if !ok || !c.HasValidAcceptance() || !domain.ValidGitRevision(c.Revision) {
		memo[cardID] = false
		return false
	}
	if len(c.Acceptance.Dependencies) != len(c.DependsOn) {
		memo[cardID] = false
		return false
	}
	visiting[cardID] = true
	defer delete(visiting, cardID)

	pinned := make(map[string]domain.CardDependencyAcceptance, len(c.Acceptance.Dependencies))
	for _, d := range c.Acceptance.Dependencies {
		pinned[d.CardID] = d
	}
	for _, depID := range c.DependsOn {
		if !cardAcceptanceValid(depID, cards, memo, visiting) {
			memo[cardID] = false
			return false
		}
		dep := cards[depID]
		got, exists := pinned[depID]
		if !exists || got.Version != dep.Acceptance.Version || got.Revision != dep.Acceptance.Revision {
			memo[cardID] = false
			return false
		}
	}
	memo[cardID] = true
	return true
}

// cardDependencyReady reports whether prerequisite depID satisfies card's
// dependency requirement under protocolVersion. Unknown protocols fail closed.
func cardDependencyReady(protocolVersion string, card domain.RequestCard, depID string, cards map[string]domain.RequestCard, memo map[string]bool) bool {
	if depID == card.ID {
		return false
	}
	switch protocolVersion {
	case domain.RequestProtocolLegacy:
		dep, ok := cards[depID]
		return ok && dep.State == "done"
	case domain.RequestProtocolReviewFlow:
		visiting := map[string]bool{card.ID: true}
		return cardAcceptanceValid(depID, cards, memo, visiting)
	default:
		return false
	}
}

// cardWorkStageRunnable reports whether a developer card is in a runnable work
// stage under protocolVersion, matching internal/store/acp.go:developerWorkStageSQL.
func cardWorkStageRunnable(protocolVersion string, c domain.RequestCard) bool {
	if !domain.SupportedRequestProtocol(protocolVersion) {
		return false
	}
	if (c.State == "planned" || c.State == "development") && !c.InConsultation() {
		return true
	}
	return protocolVersion == domain.RequestProtocolReviewFlow &&
		domain.CardReviewStage(c.State) &&
		c.ReviewStatus == domain.CardReviewStatusReworkRequested
}

func cloneRequestCard(src domain.RequestCard) domain.RequestCard {
	cp := src
	cp.DependsOn = slices.Clone(src.DependsOn)
	cp.UnsatisfiedDependencies = slices.Clone(src.UnsatisfiedDependencies)
	if src.DependenciesReady != nil {
		v := *src.DependenciesReady
		cp.DependenciesReady = &v
	}
	if src.Acceptance != nil {
		acc := *src.Acceptance
		acc.Dependencies = slices.Clone(src.Acceptance.Dependencies)
		cp.Acceptance = &acc
	}
	return cp
}

func cloneRequestCardsMap(src map[string]domain.RequestCard) map[string]domain.RequestCard {
	if len(src) == 0 {
		return nil
	}
	cp := make(map[string]domain.RequestCard, len(src))
	for k, v := range src {
		cp[k] = cloneRequestCard(v)
	}
	return cp
}
