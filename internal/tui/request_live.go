package tui

import (
	"fmt"
	"strings"
	"time"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

func (row RequestRow) appendOperationalKey(b *strings.Builder) {
	if r := row.running; r != nil {
		fmt.Fprintf(b, "|running:%q:%q:%q:%q", r.Participant, r.ClaimID, r.TurnPhase, derefString(r.CardID))
	}
	if q := row.queued; q != nil {
		fmt.Fprintf(b, "|queue:%q:%q:%q:%d", q.Participant, derefString(q.CardID), q.QueueReason, q.SetupRetryCount)
	}
	if rv := row.activeReview; rv != nil {
		fmt.Fprintf(b, "|review:%q:%q", rv.ID, rv.State)
	}
	if pa := row.PlanApproval; pa != nil && pa.Required {
		fmt.Fprintf(b, "|plan:%q:%d:%q", pa.Status, pa.CurrentProposalVersion, pa.BlockID)
	}
}

func requestOperationalKey(snap OverviewSnapshot, requestID string) string {
	row, found := snap.findRequestRow(requestID)
	if !found {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s|%s|%d|%d|%d", row.ProjectID, row.State, row.CardVersionSum, row.OpenQuestions, row.ActiveBlockers)
	row.appendOperationalKey(&b)
	appendRequestAttentionKey(&b, snap.Attention, requestID)
	return b.String()
}

func appendRequestAttentionKey(b *strings.Builder, attention []AttentionItem, requestID string) {
	for _, item := range attention {
		if item.RequestID == requestID {
			fmt.Fprintf(b, "|%q:%q:%q", item.Key, item.Since, item.BlockSource)
			if item.Review != nil {
				fmt.Fprintf(b, ":%q:%q", item.Review.ID, item.Review.State)
			}
		}
	}
}

func requestLiveKey(snap OverviewSnapshot, requestID string) string {
	key := requestOperationalKey(snap, requestID)
	if key != "" || (!snap.OpenTruncated && !snap.QueuedTruncated && !snap.DoneTruncated) {
		return key
	}
	// A missing row in a bounded list has its own read context. Changes to
	// the active projects and priority tiers also invalidate unlisted reads.
	var b strings.Builder
	fmt.Fprintf(&b, "unlisted:%t:%t:%t:%t:%t", snap.OpenTruncated, snap.ActiveTruncated, snap.AttentionTruncated,
		snap.QueuedTruncated, snap.DoneTruncated)
	if snap.OpenTruncated || snap.QueuedTruncated {
		for _, project := range snap.Projects {
			fmt.Fprintf(&b, ":%q", project.ID)
		}
		appendRequestAttentionKey(&b, snap.Attention, requestID)
	}
	return b.String()
}

func confirmedRequestQueues(row RequestRow, live store.LiveMetrics) []store.LiveQueuedItem {
	q := row.queued
	if row.ActiveBlockers > 0 || row.activeReview != nil || (q == nil && row.running == nil) {
		return nil
	}
	var queues []store.LiveQueuedItem
	matched := q == nil
	for _, item := range live.Queued {
		if !queueBelongsToRequest(row, item) {
			continue
		}
		if q != nil && q.Participant == item.Participant {
			if !queueMatchesOverview(q, item) {
				continue
			}
			matched = true
		}
		queues = append(queues, item)
	}
	if !matched {
		return nil
	}
	return queues
}

func queueBelongsToRequest(row RequestRow, item store.LiveQueuedItem) bool {
	if item.ProjectID != row.ProjectID || item.RequestID != row.RequestID || item.RequestState != row.State ||
		item.Participant == "" || (row.running != nil && row.running.Participant == item.Participant) {
		return false
	}
	if item.Participant == domain.Coordinator {
		return item.Role == domain.Coordinator && item.CardID == nil && row.OpenQuestions == 0
	}
	return row.State == "in_progress" && item.Role == "developer" && derefString(item.CardID) == item.Participant
}

func queueMatchesOverview(q *store.OverviewQueued, item store.LiveQueuedItem) bool {
	// Overview collapses runnable directed messages into ready_for_slot.
	return item.Role == q.Role && derefString(item.CardID) == derefString(q.CardID) &&
		item.SetupRetryCount == q.SetupRetryCount &&
		(q.QueueReason == item.QueueReason || (q.QueueReason == "ready_for_slot" && item.QueueReason == "directed_message"))
}

func matchingRequestTurn(row RequestRow, live store.LiveMetrics) *store.LiveRunningItem {
	r := row.running
	if r == nil || r.ClaimID == "" || r.Participant == "" {
		return nil
	}
	for i := range live.Running {
		item := &live.Running[i]
		if item.ProjectID == row.ProjectID && item.RequestID == row.RequestID && item.RequestState == row.State &&
			item.ClaimID == r.ClaimID && item.Participant == r.Participant && item.TurnPhase == r.TurnPhase &&
			item.Role == r.Role && derefString(item.CardID) == derefString(r.CardID) {
			return item
		}
	}
	return nil
}

func requestRetryDeadline(d *RequestDetail, q store.LiveQueuedItem) (time.Time, bool) {
	asOf, okAsOf := parseRFC3339Time(d.Metrics.Window.AsOf)
	retry, okRetry := parseRFC3339Time(derefString(q.RetryAfter))
	if q.QueueReason != "setup_retry_backoff" || !okAsOf || !okRetry || d.metricsStartedAt.IsZero() {
		return time.Time{}, false
	}
	return d.metricsStartedAt.Add(retry.Sub(asOf)), true
}

func (d *RequestDetail) hasCurrentLive(s *State, row RequestRow) bool {
	if d.metricsOverview == "" || d.metricsOverview != requestOperationalKey(s.Snapshot, d.RequestID) {
		return false
	}
	return d.metricsMatchRequest(row)
}

func (d *RequestDetail) metricsMatchRequest(row RequestRow) bool {
	m := d.Metrics
	if d.MetricsFailed || m == nil {
		return false
	}
	_, hasTime := parseRFC3339Time(m.Window.AsOf)
	return hasTime && m.RequestID == row.RequestID && m.ProjectID == row.ProjectID && m.Flow.State == row.State
}

func (d *RequestDetail) closingRequestRow(s *State, row RequestRow, visible bool) (RequestRow, bool) {
	if s.Status != StatusFresh {
		return row, false
	}
	if visible {
		return row, d.hasCurrentLive(s, row)
	}
	if !s.Snapshot.DoneTruncated {
		return row, false
	}
	return d.unlistedLiveRow(s.Snapshot, "done")
}

func (d *RequestDetail) unlistedLiveRow(snap OverviewSnapshot, state string) (RequestRow, bool) {
	req := d.Request
	if d.metricsOverview == "" || d.metricsOverview != requestLiveKey(snap, d.RequestID) ||
		req == nil || req.ID != d.RequestID || req.ProjectID == "" || req.State != state {
		return RequestRow{}, false
	}
	row := RequestRow{RequestID: req.ID, ProjectID: req.ProjectID, State: req.State}
	return row, d.metricsMatchRequest(row)
}

func (d *RequestDetail) confirmedUnlistedQueue(s *State) *store.LiveQueuedItem {
	if s.Status != StatusFresh || !s.Snapshot.QueuedTruncated {
		return nil
	}
	row, ok := d.unlistedLiveRow(s.Snapshot, "todo")
	if !ok || !d.Request.HasSupportedProtocol() || !unlistedQueueAllowed(s.Snapshot, row) {
		return nil
	}
	live := d.Metrics.Live
	if len(live.Queued) != 1 || len(live.Running) != 0 || len(live.WaitingForOwner) != 0 ||
		len(live.Blocked) != 0 || len(live.DependencyWaiting) != 0 {
		return nil
	}
	q := &live.Queued[0]
	if !queueBelongsToRequest(row, *q) || q.CardStage != nil {
		return nil
	}
	if !unlistedQueueReasonKnown(*q) {
		return nil
	}
	return q
}

func unlistedQueueAllowed(snap OverviewSnapshot, row RequestRow) bool {
	if !snap.hasProject(row.ProjectID) {
		return false
	}
	for _, item := range snap.Attention {
		if item.ProjectID == row.ProjectID && item.RequestID == row.RequestID {
			return false
		}
	}
	return true
}

func appendRequestLiveLines(lines []styledLine, s *State, d *RequestDetail, width int, now time.Time) []styledLine {
	row, visible := s.findRequestRow(d.RequestID)
	state := row.State
	if !visible && d.Request != nil {
		state = d.Request.State
	}
	if state == "done" {
		if row, current := d.closingRequestRow(s, row, visible); current {
			return appendClosingRequestTurn(lines, s, row, d.Metrics.Live.Running, width)
		}
		return lines
	}
	if state == domain.RequestClosedExternal || state == domain.RequestPlanRejected {
		return lines
	}
	if !visible || s.Status != StatusFresh {
		return appendUnlistedRequestLive(lines, s, d, width, now)
	}
	lines, reviewBlocked := appendRequestReviewBlocker(lines, s, row, width)
	if !d.hasCurrentLive(s, row) {
		return appendRequestLiveUncertain(lines, s, width)
	}
	turn := matchingRequestTurn(row, d.Metrics.Live)
	queues := confirmedRequestQueues(row, d.Metrics.Live)
	if !requestLiveMatches(row, d.Metrics.Live, turn, queues) {
		return appendRequestLiveUncertain(lines, s, width)
	}
	if turn != nil {
		lines = appendRequestTurnLines(lines, row, turn, s, width, now)
	}
	if rv := row.activeReview; rv != nil {
		text := fmt.Sprintf("revmux · раунд %d · %s · %s", rv.Round, reviewStateRU(rv.State), rv.Profile)
		lines = appendWrappedSection(lines, "Активное ревью:", text, width, ansiCyan, s.Secret)
	}
	for _, q := range queues {
		lines = appendRequestQueueLine(lines, s, d, row.queued, q, width, now)
	}
	return appendRequestWaitLines(lines, s, d, row, width, reviewBlocked)
}

func appendUnlistedRequestLive(lines []styledLine, s *State, d *RequestDetail, width int, now time.Time) []styledLine {
	if queue := d.confirmedUnlistedQueue(s); queue != nil {
		return appendRequestQueueLine(lines, s, d, nil, *queue, width, now)
	}
	if detail, ok := d.confirmedUnlistedInProgress(s); ok {
		return detail.appendLines(lines, s, d, width, now)
	}
	return appendRequestLiveUncertain(lines, s, width)
}

func appendRequestQueueLine(lines []styledLine, s *State, d *RequestDetail, overview *store.OverviewQueued, q store.LiveQueuedItem, width int, now time.Time) []styledLine {
	text := queueSubject(d, overview, q) + " · " + requestQueueText(d, q, now)
	return appendWrappedSection(lines, "Ожидание запуска:", text, width, ansiYellow, s.Secret)
}

// Done overview rows have no ACP projection. The request metrics can still
// confirm the coordinator's current turn between close and turn completion.
func appendClosingRequestTurn(lines []styledLine, s *State, row RequestRow, turns []store.LiveRunningItem, width int) []styledLine {
	for _, turn := range turns {
		if turn.RequestID != row.RequestID || turn.ProjectID != row.ProjectID || turn.RequestState != row.State ||
			turn.Participant != domain.Coordinator || turn.Role != domain.Coordinator || turn.CardID != nil ||
			strings.TrimSpace(turn.ClaimID) == "" || (turn.TurnPhase != "setup" && turn.TurnPhase != "running") {
			continue
		}
		agent := formatAgentSpec(turn.Role, turn.Adapter, turn.ConfiguredModel)
		return appendRequestTurnLine(lines, s, width, agent, turn.TurnPhase, turn.ElapsedMS)
	}
	return lines
}

func requestLiveMatches(row RequestRow, live store.LiveMetrics, turn *store.LiveRunningItem, queues []store.LiveQueuedItem) bool {
	if turn == nil && (row.running != nil || len(live.Running) > 0) {
		return false
	}
	if row.queued != nil {
		return len(queues) > 0
	}
	return len(live.Queued) == 0 || turn != nil || row.activeReview != nil
}

func appendRequestLiveUncertain(lines []styledLine, s *State, width int) []styledLine {
	text := "Состояние уточняется"
	if !s.Snapshot.FetchedAt.IsZero() {
		text += " · последний снимок в " + s.Snapshot.FetchedAt.Format("15:04:05")
	}
	return appendWrappedSection(lines, "Исполнитель и ожидание:", text, width, ansiYellow, s.Secret)
}

func requestSubject(role string, cardID *string, task string) string {
	who := roleLabelRU(role)
	if cardID != nil && *cardID != "" {
		if task == "" {
			task = "карточка " + ShortID(*cardID)
		}
		who += " · " + task
	}
	return who
}

func queueSubject(d *RequestDetail, overview *store.OverviewQueued, q store.LiveQueuedItem) string {
	if q.CardID != nil {
		for _, card := range d.Cards {
			if card.ID == *q.CardID && card.RequestID == q.RequestID && card.Title != "" {
				return requestSubject(q.Role, q.CardID, card.Title)
			}
		}
		if overview != nil && overview.Participant == q.Participant {
			return requestSubject(q.Role, q.CardID, derefString(overview.CardTitle))
		}
	}
	return requestSubject(q.Role, q.CardID, "")
}

func appendRequestTurnLines(lines []styledLine, row RequestRow, turn *store.LiveRunningItem, s *State, width int, now time.Time) []styledLine {
	r := row.running
	fact := r.LastActivity
	if r.TurnPhase == "setup" {
		fact = nil
	}
	text := formatAgentSpec(r.Role, r.Adapter, r.ConfiguredModel)
	if r.CardID != nil {
		text += " · " + row.CurrentTask
	}
	lines = appendRequestTurnLine(lines, s, width, text, r.TurnPhase, turn.ElapsedMS)
	fetchedAt := s.Snapshot.activityFetchedAt[row.RequestID]
	if fetchedAt.IsZero() {
		fetchedAt = s.Snapshot.FetchedAt
	}
	return appendWrappedSection(lines, "Последнее действие:", requestActivityText(fact, fetchedAt, now),
		width, ansiDim, s.Secret)
}

func appendRequestTurnLine(lines []styledLine, s *State, width int, agent, phase string, elapsed *int64) []styledLine {
	label := "ход запущен"
	if phase == "setup" {
		label = "подготовка"
	}
	text := agent + " · " + label + " · длительность хода " + FormatDurationMS(elapsed)
	return appendWrappedSection(lines, "Сейчас выполняется:", text, width, ansiGreen, s.Secret)
}

func requestActivityText(fact *store.OverviewActivity, fetchedAt, now time.Time) string {
	if fact == nil || !(domain.ACPActivity{Kind: fact.Kind, Status: fact.Status}).Valid() {
		return "Нет подробностей от адаптера"
	}
	if _, ok := parseRFC3339Time(fact.ObservedAt); !ok || fact.AgeMS < 0 {
		return "Нет подробностей от адаптера"
	}
	kinds := map[string]string{
		"read": "Чтение", "edit": "Изменение", "delete": "Удаление", "move": "Перемещение",
		"search": "Поиск", "execute": "Выполнение", "fetch": "Получение данных",
	}
	statuses := map[string]string{
		"pending": "сообщено о намерении, исход неизвестен", "in_progress": "сообщено о запуске, исход неизвестен",
		"completed": "сообщено о завершении", "failed": "сообщено об ошибке",
	}
	age := fact.AgeMS + max(0, now.Sub(fetchedAt).Milliseconds())
	return fmt.Sprintf("%s · %s · %s назад", kinds[fact.Kind], statuses[fact.Status], FormatDurationMS(&age))
}

func requestQueueText(d *RequestDetail, q store.LiveQueuedItem, now time.Time) string {
	switch q.QueueReason {
	case "ready_for_slot":
		return "Готово к запуску · причина задержки неизвестна"
	case "directed_message":
		return "Адресованное сообщение ожидает запуска"
	case "setup_retry_backoff":
		deadline, ok := requestRetryDeadline(d, q)
		if !ok {
			return "Задержка повтора подготовки · время повтора неизвестно"
		}
		if !now.Before(deadline) {
			return "Задержка повтора подготовки · ожидается обновление"
		}
		return "Задержка повтора подготовки · повтор после " + *q.RetryAfter
	default:
		return "Причина неизвестна"
	}
}

func appendRequestWaitLines(lines []styledLine, s *State, d *RequestDetail, row RequestRow, width int, reviewBlocked bool) []styledLine {
	live := d.Metrics.Live
	if row.running == nil && row.queued == nil && row.activeReview == nil &&
		len(live.Queued) == 0 && len(live.DependencyWaiting) == 0 &&
		row.OpenQuestions == 0 && len(live.WaitingForOwner) == 0 && row.ActiveBlockers == 0 && len(live.Blocked) == 0 {
		return appendWrappedSection(lines, "Ожидание:", "Причина неизвестна", width, ansiDim, s.Secret)
	}
	return appendRequestConfirmedWaits(lines, s, d, row, width, reviewBlocked)
}

func appendRequestReviewBlocker(lines []styledLine, s *State, row RequestRow, width int) ([]styledLine, bool) {
	if row.ActiveBlockers == 0 {
		return lines, false
	}
	for _, item := range s.Snapshot.Attention {
		if item.ProjectID == row.ProjectID && item.RequestID == row.RequestID && item.Kind == AttentionBlocker &&
			item.Participant == domain.Coordinator && item.BlockSource == domain.RequestBlockSourceReview &&
			item.Review != nil && item.Review.ID != "" && domain.ValidRequestBlockReviewState(string(item.Review.State)) {
			text := fmt.Sprintf("revmux · %s · раунд %d (%s) · %s",
				roleLabelRU(item.Participant), item.Review.Round, ShortID(item.Review.ID), item.BlockerKind)
			if item.Review.StopReason != "" {
				text += " · " + item.Review.StopReason
			}
			return appendWrappedSection(lines, "Блокировка:", text, width, ansiRed, s.Secret), true
		}
	}
	return lines, false
}

func appendRequestConfirmedWaits(lines []styledLine, s *State, d *RequestDetail, row RequestRow, width int, reviewBlocked bool) []styledLine {
	live := d.Metrics.Live
	var questions, blockers int
	for _, item := range s.Snapshot.Attention {
		if item.ProjectID != row.ProjectID || item.RequestID != row.RequestID {
			continue
		}
		switch item.Kind {
		case AttentionQuestion:
			if text, confirmed := currentQuestionText(d, item); confirmed {
				lines = appendWrappedSection(lines, "Вопрос владельцу ("+item.Author+"):", text, width, ansiYellow, s.Secret)
				questions++
			}
		case AttentionBlocker:
			if item.BlockSource == domain.RequestBlockSourceReview {
				continue
			}
			if text, confirmed := currentBlockerText(d, item); confirmed {
				lines = appendWrappedSection(lines, "Блокировка:", text, width, ansiRed, s.Secret)
				blockers++
			}
		}
	}
	lines = appendRequestDependencies(lines, s, row, live.DependencyWaiting, width)
	wantBlockers := row.ActiveBlockers
	metricsBlockers := len(live.Blocked)
	if reviewBlocked {
		wantBlockers--
		for _, b := range live.Blocked {
			if b.RequestID == row.RequestID && b.ProjectID == row.ProjectID && b.Participant == domain.Coordinator {
				metricsBlockers--
			}
		}
	}
	if questions != row.OpenQuestions || questions != len(live.WaitingForOwner) ||
		blockers != wantBlockers || blockers != metricsBlockers {
		lines = appendRequestLiveUncertain(lines, s, width)
	}
	return lines
}

func appendRequestDependencies(lines []styledLine, s *State, row RequestRow, dependencies []store.LiveDependencyWaitItem, width int) []styledLine {
	for _, dep := range dependencies {
		if dep.ProjectID != row.ProjectID || dep.RequestID != row.RequestID || dep.CardID == "" || len(dep.UnfinishedDependencies) == 0 {
			continue
		}
		ids := make([]string, 0, len(dep.UnfinishedDependencies))
		for _, id := range dep.UnfinishedDependencies {
			ids = append(ids, ShortID(id))
		}
		text := fmt.Sprintf("Карточка %s ждёт %s", ShortID(dep.CardID), strings.Join(ids, ", "))
		lines = appendWrappedSection(lines, "Незавершённые зависимости:", text, width, ansiYellow, s.Secret)
	}
	return lines
}

func currentQuestionText(d *RequestDetail, item AttentionItem) (string, bool) {
	for _, q := range d.Metrics.Live.WaitingForOwner {
		if q.ProjectID == item.ProjectID && q.RequestID == item.RequestID && q.DecisionID == item.DecisionID {
			for _, dec := range d.Decisions {
				if dec.ID == q.DecisionID {
					if strings.TrimSpace(dec.Choice) != "" || dec.AnsweredAt != "" {
						return "", false
					}
					return dec.Question, true
				}
			}
			return item.QuestionPreview, true
		}
	}
	return "", false
}

func currentBlockerText(d *RequestDetail, item AttentionItem) (string, bool) {
	for _, b := range d.Metrics.Live.Blocked {
		if b.ProjectID != item.ProjectID || b.RequestID != item.RequestID || b.Participant != item.Participant ||
			derefString(b.CardID) != item.CardID {
			continue
		}
		liveSince := derefString(b.BlockedSince)
		allowUntimestampedAcc := item.BlockSource == domain.RequestBlockSourceAcceptanceCheck && liveSince == "" && !hasACPBlockerMetadata(&b.Blocker)
		if liveSince != item.Since && !allowUntimestampedAcc {
			continue
		}
		who := requestSubject(b.Role, b.CardID, item.CardTitle)
		text := who + " · " + item.BlockerKind
		if !d.ChannelTruncated && !d.ChannelFailed {
			for _, notice := range d.BlockerNotices {
				if notice.Participant == item.Participant && notice.BlockSource == item.BlockSource && notice.Notice != "" {
					return text + " · " + notice.Notice, true
				}
			}
		}
		return text, true
	}
	return "", false
}
