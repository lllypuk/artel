package tui

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

func requestMayBeOmitted(snap OverviewSnapshot, req *domain.Request) bool {
	return req != nil && (req.State == "todo" && snap.QueuedTruncated ||
		req.State == "in_progress" && snap.OpenTruncated)
}

type unlistedInProgress struct {
	row             RequestRow
	protocolVersion string
	cards           map[string]domain.RequestCard
	questions       []domain.RequestDecision
	review          *domain.RequestReview
}

func (d *RequestDetail) confirmedUnlistedInProgress(s *State) (unlistedInProgress, bool) {
	snap := s.Snapshot
	if s.Status != StatusFresh || !snap.OpenTruncated || d.HistoryClipped || d.CardsFailed || d.ReviewsFailed || d.DecisionsFailed {
		return unlistedInProgress{}, false
	}
	row, ok := d.unlistedLiveRow(snap, "in_progress")
	if !ok || !snap.hasProject(row.ProjectID) {
		return unlistedInProgress{}, false
	}
	detail := unlistedInProgress{
		row:             row,
		protocolVersion: d.Request.ProtocolVersion,
		cards:           make(map[string]domain.RequestCard),
	}
	for _, card := range d.Cards {
		if card.RequestID == row.RequestID {
			detail.cards[card.ID] = card
		}
	}
	if len(d.Reviews) > 0 {
		latest := &d.Reviews[len(d.Reviews)-1]
		if latest.RequestID == row.RequestID && (latest.State == domain.RequestReviewPending || latest.State == domain.RequestReviewRunning) {
			detail.review = latest
		}
	}
	live := d.Metrics.Live
	// A fully sampled priority tier would have included this request. A
	// newer metrics snapshot can see a turn or blocker first; wait for the
	// overview in that case, even if the ordinary in-progress list is capped.
	if !detail.priorityAllows(snap, live) || !detail.assignmentsMatch(live) || !detail.dependenciesMatch(live.DependencyWaiting) {
		return unlistedInProgress{}, false
	}
	if !detail.matchQuestions(d, live.WaitingForOwner) || !detail.attentionMatches(snap.Attention, live.Blocked) {
		return unlistedInProgress{}, false
	}
	return detail, true
}

func (d unlistedInProgress) priorityAllows(snap OverviewSnapshot, live store.LiveMetrics) bool {
	return (snap.ActiveTruncated || (len(live.Running) == 0 && d.review == nil)) &&
		(snap.AttentionTruncated || (len(live.Blocked) == 0 && len(live.WaitingForOwner) == 0))
}

func (d unlistedInProgress) matchesAssignment(projectID, requestID, state, role, participant string, cardID, stage *string) bool {
	if projectID != d.row.ProjectID || requestID != d.row.RequestID || state != d.row.State || participant == "" {
		return false
	}
	if participant == domain.Coordinator {
		return role == domain.Coordinator && cardID == nil && stage == nil
	}
	card, ok := d.cards[participant]
	return role == "developer" && derefString(cardID) == participant && ok && card.State == derefString(stage)
}

func (d unlistedInProgress) assignmentsMatch(live store.LiveMetrics) bool {
	if len(live.Blocked) > 0 && len(live.Queued) > 0 {
		return false
	}
	seen := make(map[string]bool)
	for _, turn := range live.Running {
		if seen[turn.Participant] || !d.matchesAssignment(turn.ProjectID, turn.RequestID, turn.RequestState, turn.Role, turn.Participant, turn.CardID, turn.CardStage) ||
			strings.TrimSpace(turn.ClaimID) == "" || (turn.TurnPhase != "setup" && turn.TurnPhase != "running") {
			return false
		}
		seen[turn.Participant] = true
	}
	for _, q := range live.Queued {
		if seen[q.Participant] || !d.matchesAssignment(q.ProjectID, q.RequestID, q.RequestState, q.Role, q.Participant, q.CardID, q.CardStage) ||
			!unlistedQueueReasonKnown(q) || !d.queueAgreesWithWaits(q, live) {
			return false
		}
		seen[q.Participant] = true
	}
	for _, b := range live.Blocked {
		if seen[b.Participant] || !d.matchesAssignment(b.ProjectID, b.RequestID, b.RequestState, b.Role, b.Participant, b.CardID, b.CardStage) {
			return false
		}
		seen[b.Participant] = true
	}
	return true
}

func unlistedQueueReasonKnown(q store.LiveQueuedItem) bool {
	switch q.QueueReason {
	case "ready_for_slot", "directed_message":
		return q.RetryAfter == nil
	case "setup_retry_backoff":
		return true
	default:
		return false
	}
}

func (d unlistedInProgress) queueAgreesWithWaits(q store.LiveQueuedItem, live store.LiveMetrics) bool {
	if !domain.SupportedRequestProtocol(d.protocolVersion) {
		return false
	}
	if q.Participant == domain.Coordinator {
		return len(live.WaitingForOwner) == 0
	}
	if q.QueueReason != "ready_for_slot" {
		return true
	}
	card, ok := d.cards[q.Participant]
	if !ok || !cardWorkStageRunnable(d.protocolVersion, card) {
		return false
	}
	memo := make(map[string]bool, len(d.cards))
	return !slices.ContainsFunc(card.DependsOn, func(id string) bool {
		return !cardDependencyReady(d.protocolVersion, card, id, d.cards, memo)
	})
}

func (d unlistedInProgress) dependenciesMatch(deps []store.LiveDependencyWaitItem) bool {
	memo := make(map[string]bool, len(d.cards))
	for _, dep := range deps {
		card, ok := d.cards[dep.CardID]
		if dep.ProjectID != d.row.ProjectID || dep.RequestID != d.row.RequestID ||
			!ok || card.State == "done" || dep.Stage != card.State || len(dep.UnfinishedDependencies) == 0 {
			return false
		}
		for _, id := range dep.UnfinishedDependencies {
			if !slices.Contains(card.DependsOn, id) || cardDependencyReady(d.protocolVersion, card, id, d.cards, memo) {
				return false
			}
		}
	}
	return true
}

func (d *unlistedInProgress) matchQuestions(detail *RequestDetail, waits []store.LiveOwnerWaitItem) bool {
	for _, dec := range detail.Decisions {
		if dec.RequestID != d.row.RequestID || dec.AnsweredAt != "" || strings.TrimSpace(dec.Choice) != "" {
			continue
		}
		if !slices.ContainsFunc(waits, func(wait store.LiveOwnerWaitItem) bool {
			return wait.ProjectID == d.row.ProjectID && wait.RequestID == d.row.RequestID && wait.DecisionID == dec.ID && wait.Author == dec.Author
		}) {
			return false
		}
		d.questions = append(d.questions, dec)
	}
	return len(d.questions) == len(waits)
}

func (d unlistedInProgress) attentionMatches(attention []AttentionItem, blockers []store.LiveBlockedItem) bool {
	for _, item := range attention {
		if item.ProjectID != d.row.ProjectID || item.RequestID != d.row.RequestID {
			continue
		}
		switch item.Kind {
		case AttentionQuestion:
			if !slices.ContainsFunc(d.questions, func(dec domain.RequestDecision) bool { return dec.ID == item.DecisionID }) {
				return false
			}
		case AttentionBlocker:
			if !slices.ContainsFunc(blockers, func(block store.LiveBlockedItem) bool {
				return block.Participant == item.Participant && derefString(block.CardID) == item.CardID &&
					(item.BlockSource == domain.RequestBlockSourceReview || derefString(block.BlockedSince) == item.Since)
			}) {
				return false
			}
		}
	}
	return true
}

func (d unlistedInProgress) appendLines(lines []styledLine, s *State, detail *RequestDetail, width int, now time.Time) []styledLine {
	before := len(lines)
	live := detail.Metrics.Live
	for _, turn := range live.Running {
		agent := formatAgentSpec(turn.Role, turn.Adapter, turn.ConfiguredModel)
		if turn.CardID != nil {
			agent += " · " + d.cards[*turn.CardID].Title
		}
		lines = appendRequestTurnLine(lines, s, width, agent, turn.TurnPhase, turn.ElapsedMS)
	}
	if d.review != nil {
		text := fmt.Sprintf("revmux · раунд %d · %s · %s", d.review.Round, reviewStateRU(d.review.State), d.review.Profile)
		lines = appendWrappedSection(lines, "Активное ревью:", text, width, ansiCyan, s.Secret)
	} else {
		for _, q := range live.Queued {
			lines = appendRequestQueueLine(lines, s, detail, nil, q, width, now)
		}
	}
	for _, question := range d.questions {
		lines = appendWrappedSection(lines, "Вопрос владельцу ("+roleLabelRU(question.Author)+"):", question.Question, width, ansiYellow, s.Secret)
	}
	lines = d.appendBlockers(lines, s, live.Blocked, width)
	lines = appendRequestDependencies(lines, s, d.row, live.DependencyWaiting, width)
	if len(lines) == before {
		return appendRequestLiveUncertain(lines, s, width)
	}
	return lines
}

func (d unlistedInProgress) appendBlockers(lines []styledLine, s *State, blockers []store.LiveBlockedItem, width int) []styledLine {
	for _, b := range blockers {
		// Metrics confirm the assignment is blocked, but an older ACP turn
		// may not be the source of a coordinator's current revmux block.
		text := requestSubject(b.Role, b.CardID, d.cards[derefString(b.CardID)].Title) + " · назначение заблокировано"
		lines = appendWrappedSection(lines, "Блокировка:", text, width, ansiRed, s.Secret)
	}
	return lines
}
