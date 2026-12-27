package tui

import (
	"fmt"
	"strings"
	"time"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

func assistanceSourceRU(src domain.ExternalAssistanceSource) string {
	switch src {
	case domain.ExternalAssistanceHuman:
		return "человек (заявлено, human)"
	case domain.ExternalAssistanceInitiatorAgent:
		return "агент-инициатор (заявлено, initiator_agent)"
	case domain.ExternalAssistanceUnknown:
		return "неизвестно (unknown)"
	default:
		clean := SanitizeInline(string(src))
		if clean == "" {
			return "неизвестно"
		}
		return clean
	}
}

func boolRU(v *bool) string {
	if v == nil {
		return "н/д"
	}
	if *v {
		return "да"
	}
	return "нет"
}

func acceptanceHeaderState(d *RequestAcceptanceDetail) (state, asOf string) {
	if d.hasUsableMetrics() {
		state = d.Metrics.Flow.State
		asOf = d.Metrics.Window.AsOf
	}
	if state == "" && d.Reviews != nil {
		state = d.Reviews.RequestState
	}
	if state == "" {
		state = d.RequestState
	}
	if asOf == "" && d.Reviews != nil {
		asOf = d.Reviews.Window.AsOf
	}
	return state, asOf
}

func appendAcceptanceHeader(d *RequestAcceptanceDetail, width int, secret string) []styledLine {
	state, asOf := acceptanceHeaderState(d)
	hdr := fmt.Sprintf("ПРИЁМКА И ПОМОЩЬ — Запрос %s", ShortID(d.RequestID))
	if d.ProjectName != "" {
		hdr += " · Проект: " + SanitizeInline(RedactSecret(d.ProjectName, secret))
	}
	if state != "" {
		hdr += " · " + requestStateRU(state)
	}
	if clk := formatSnapshotClock(asOf); clk != "" {
		hdr += " · Снимок: " + clk
	}
	lines := appendIndentedWrapped(nil, " ", hdr, width, ansiBoldCyn, secret)
	if d.RequestGoal != "" {
		goal := SanitizeInline(RedactSecret(d.RequestGoal, secret))
		goalBudget := max(20, width-DisplayWidth(" Цель: "))
		lines = append(lines, styledLine{text: " Цель: " + Truncate(goal, goalBudget)})
	}
	return lines
}

func appendAcceptanceStaleBanner(lines []styledLine, label, errMsg, asOf, extra string, width int, secret string) []styledLine {
	msg := "Не удалось обновить " + label + ": " + errMsg
	if clk := formatSnapshotClock(asOf); clk != "" {
		msg += " (показаны прежние данные от " + clk
	} else {
		msg += " (показаны прежние данные"
	}
	if extra != "" {
		msg += "; " + extra
	}
	msg += ")"
	return appendIndentedWrapped(lines, " ! ", msg, width, ansiYellow, secret)
}

func appendAcceptanceWarnings(lines []styledLine, d *RequestAcceptanceDetail, width int, secret string) []styledLine {
	if d.finalPending() {
		lines = appendIndentedWrapped(lines, " ! ", "Итоговые данные ещё подтверждаются. Обновить вручную — r.", width, ansiYellow, secret)
	}
	if d.MetricsStale && d.MetricsError != "" {
		asOf := ""
		if d.Metrics != nil {
			asOf = d.Metrics.Window.AsOf
		}
		lines = appendAcceptanceStaleBanner(lines, "данные запроса (stats request)", d.MetricsError, asOf, "вывод об автономной приёмке по устаревшему снимку не подтверждён", width, secret)
	}
	if d.ReviewsStale && d.ReviewsError != "" {
		asOf := ""
		if d.Reviews != nil {
			asOf = d.Reviews.Window.AsOf
		}
		lines = appendAcceptanceStaleBanner(lines, "итог финального ревью (stats reviews)", d.ReviewsError, asOf, "", width, secret)
	}
	if acceptanceSnapshotsDisagree(d) {
		lines = appendIndentedWrapped(lines, " ! ", "Снимки stats request и stats reviews сняты в разные моменты (идёт обновление); итог приёмки не подтверждён.", width, ansiYellow, secret)
	}
	if d.RequestStale && d.RequestError != "" {
		lines = appendAcceptanceStaleBanner(lines, "метаданные запроса", d.RequestError, "", "", width, secret)
	}
	if d.CardsStale && d.CardsError != "" {
		lines = appendAcceptanceStaleBanner(lines, "названия карточек", d.CardsError, "", "", width, secret)
	}
	if d.TransitionsStale && d.TransitionsError != "" {
		lines = appendAcceptanceStaleBanner(lines, "переходы карточек", d.TransitionsError, "", "", width, secret)
	}
	if d.DecisionsStale && d.DecisionsError != "" {
		lines = appendAcceptanceStaleBanner(lines, "список решений", d.DecisionsError, "", "", width, secret)
	}
	if d.LatestReviewStale && d.LatestReviewError != "" {
		lines = appendAcceptanceStaleBanner(lines, "историю ревью", d.LatestReviewError, "", "", width, secret)
	}
	return lines
}

func renderRequestAcceptanceBody(s *State, cur *ViewFrame, width, bodyHeight int) []styledLine {
	if cur.Acceptance == nil {
		return []styledLine{{text: "  Нет выбранного запроса.", style: ansiDim}}
	}
	d := cur.Acceptance
	lines := appendAcceptanceHeader(d, width, s.Secret)
	if !d.Loaded && !d.hasUsableMetrics() && d.Reviews == nil {
		lines = append(lines, styledLine{})
		lines = appendIndentedWrapped(lines, "  ", "Загрузка экрана «Приёмка и помощь»…", width, ansiYellow, s.Secret)
		return sliceScrolledLines(lines, cur, bodyHeight)
	}
	lines = appendAcceptanceWarnings(lines, d, width, s.Secret)
	lines = appendAcceptanceStatusSection(lines, d, width, s.Secret)
	if d.hasUsableMetrics() {
		lines = appendAcceptanceCardsSection(lines, d, width, s.Secret)
	}
	lines = appendAcceptanceFinalReviewSection(lines, d, width, s.Secret)
	if d.hasUsableMetrics() {
		lines = appendAcceptanceHelpSection(lines, d, width, s.Secret)
		lines = appendAcceptanceExternalCompletionSection(lines, d, width, s.Secret)
	}
	return sliceScrolledLines(lines, cur, bodyHeight)
}

func formatLiveBlockerSummary(b store.LiveBlockedItem, titles map[string]string, secret string) string {
	who := roleLabelRU(b.Role)
	if b.CardID != nil && *b.CardID != "" {
		who = cardDisplayName(*b.CardID, titles, secret)
	}
	if b.CardStage != nil && *b.CardStage != "" {
		who += " [" + cardStageRU(*b.CardStage) + "]"
	}
	text := fmt.Sprintf("[%s] %s", who, blockerKindRU(b.Blocker.Kind))
	var diag []string
	if b.Blocker.Outcome != nil && *b.Blocker.Outcome != "" {
		diag = append(diag, "исход="+SanitizeInline(RedactSecret(*b.Blocker.Outcome, secret)))
	}
	if b.Blocker.FailureKind != nil && *b.Blocker.FailureKind != "" {
		diag = append(diag, "сбой="+SanitizeInline(RedactSecret(*b.Blocker.FailureKind, secret)))
	}
	if b.Blocker.TurnPhase != nil && *b.Blocker.TurnPhase != "" {
		diag = append(diag, "фаза="+SanitizeInline(RedactSecret(*b.Blocker.TurnPhase, secret)))
	}
	if b.Blocker.StopReason != nil && *b.Blocker.StopReason != "" {
		diag = append(diag, "остановка="+SanitizeInline(RedactSecret(*b.Blocker.StopReason, secret)))
	}
	if len(diag) > 0 {
		text += " (" + strings.Join(diag, ", ") + ")"
	}
	if b.ElapsedMS != nil {
		text += " · длительность " + FormatReportDurationMS(b.ElapsedMS)
	}
	if b.BlockedSince != nil && *b.BlockedSince != "" {
		text += " · с " + SanitizeInline(RedactSecret(*b.BlockedSince, secret))
	}
	return text
}

type acceptanceBlockerReview struct {
	review         *domain.RequestReview
	hasFreshSource bool
	reviewStale    bool
	unverifiedNote string
}

func isTerminalReviewState(state domain.RequestReviewState) bool {
	return state == domain.RequestReviewPassed || domain.ValidRequestBlockReviewState(string(state))
}

func requestReviewFromRoundMetric(rd store.RequestReviewRoundMetrics) domain.RequestReview {
	rv := domain.RequestReview{
		ID:         rd.ReviewID,
		Round:      rd.Round,
		Cycle:      rd.Cycle,
		Profile:    rd.Profile,
		State:      rd.State,
		CreatedAt:  rd.CreatedAt,
		StartedAt:  derefString(rd.StartedAt),
		FinishedAt: derefString(rd.FinishedAt),
	}
	if rd.ExitCode != nil {
		code := *rd.ExitCode
		rv.ExitCode = &code
	}
	if rd.GatingCount != nil {
		rv.GatingCount = *rd.GatingCount
	}
	if rd.GatePassed != nil {
		rv.GatePassed = *rd.GatePassed
	}
	// stats reviews does not expose StopReason; never synthesize it from Round.
	return rv
}

func pickPreferredLatestReview(hist, stats *domain.RequestReview) *domain.RequestReview {
	switch {
	case hist == nil:
		return stats
	case stats == nil:
		return hist
	case stats.Round > hist.Round:
		return stats
	case hist.Round > stats.Round:
		return hist
	default:
		if isTerminalReviewState(stats.State) && !isTerminalReviewState(hist.State) {
			return stats
		}
		return hist
	}
}

func acceptanceReviewUnavailableReason(d *RequestAcceptanceDetail) string {
	switch {
	case !d.Loaded:
		return "данные ревью ещё загружаются"
	case d.ReviewsStale || d.LatestReviewStale:
		return "данные ревью устарели"
	case d.Reviews != nil && validateReviewRoundsIntegrity(d.Reviews) != "":
		return "данные раундов ревью неполны"
	case d.LatestReviewClipped:
		return "история ревью усечена"
	default:
		return "данные ревью недоступны"
	}
}

func resolveAcceptanceBlockerReview(d *RequestAcceptanceDetail) acceptanceBlockerReview {
	histUsable := d.LatestReviewLoaded && !d.LatestReviewClipped
	histFresh := histUsable && d.LatestReviewError == "" && !d.LatestReviewStale
	var histLatest *domain.RequestReview
	if histUsable && d.LatestReview != nil {
		histLatest = d.LatestReview
	}

	statsValid := d.Reviews != nil && validateReviewRoundsIntegrity(d.Reviews) == ""
	statsFresh := statsValid && d.hasFreshReviews()
	var statsLatest *domain.RequestReview
	if statsValid {
		if rd, ok := latestReviewRound(d.Reviews.Rounds); ok {
			rv := requestReviewFromRoundMetric(rd)
			statsLatest = &rv
		}
	}

	switch {
	case histFresh && statsFresh:
		return acceptanceBlockerReview{
			review:         pickPreferredLatestReview(histLatest, statsLatest),
			hasFreshSource: true,
		}
	case histFresh:
		return acceptanceBlockerReview{
			review:         histLatest,
			hasFreshSource: true,
		}
	case statsFresh:
		return acceptanceBlockerReview{
			review:         statsLatest,
			hasFreshSource: true,
		}
	}

	fallback := pickPreferredLatestReview(histLatest, statsLatest)
	if d.MetricsStale {
		note := ""
		if !statsValid && !histUsable {
			note = acceptanceReviewUnavailableReason(d)
		}
		return acceptanceBlockerReview{
			review:         fallback,
			reviewStale:    fallback != nil,
			unverifiedNote: note,
		}
	}
	return acceptanceBlockerReview{
		review:         fallback,
		reviewStale:    fallback != nil,
		unverifiedNote: acceptanceReviewUnavailableReason(d),
	}
}

func formatReviewBlockerSummary(d *RequestAcceptanceDetail, b store.LiveBlockedItem, rv *domain.RequestReview, reviewStale bool, secret string) string {
	who := roleLabelRU(b.Role)
	text := fmt.Sprintf("[%s] %s", who, blockerKindRU("review_"+string(rv.State)))
	var diag []string
	if rv.Round > 0 {
		diag = append(diag, fmt.Sprintf("раунд %d", rv.Round))
	}
	if prof := SanitizeInline(RedactSecret(rv.Profile, secret)); prof != "" {
		diag = append(diag, "профиль "+prof)
	}
	if rv.ExitCode != nil {
		diag = append(diag, fmt.Sprintf("код=%d", *rv.ExitCode))
	}
	if stop := SanitizeInline(RedactSecret(rv.StopReason, secret)); stop != "" {
		diag = append(diag, "остановка="+stop)
	}
	if len(diag) > 0 {
		text += " (" + strings.Join(diag, ", ") + ")"
	}
	rvTime, hasRvTime := reviewTimestamp(rv)
	sinceStr := rv.FinishedAt
	if sinceStr == "" {
		sinceStr = rv.CreatedAt
	}
	if hasRvTime && (!reviewStale || d.MetricsStale) {
		if asOf, ok := parseRFC3339Time(d.Metrics.Window.AsOf); ok && !asOf.Before(rvTime) {
			el := asOf.Sub(rvTime).Milliseconds()
			text += " · длительность " + FormatReportDurationMS(&el)
		}
	}
	if sinceStr != "" {
		text += " · с " + SanitizeInline(RedactSecret(sinceStr, secret))
	}
	if reviewStale && !d.MetricsStale {
		text += " · прежние данные ревью — актуальный раунд не подтверждён"
	}
	return text
}

func formatAcceptanceBlockerSummary(d *RequestAcceptanceDetail, b store.LiveBlockedItem, secret string) string {
	if b.Participant != domain.Coordinator {
		return formatLiveBlockerSummary(b, d.CardTitles, secret)
	}
	rev := resolveAcceptanceBlockerReview(d)
	knownSrc := ""
	if strings.HasPrefix(b.Blocker.Kind, "acceptance_check_") {
		knownSrc = domain.RequestBlockSourceAcceptanceCheck
	}
	src, _ := resolveBlockerTarget(
		b.Participant,
		knownSrc,
		derefString(b.BlockedSince),
		nil,
		rev.review,
		hasACPBlockerMetadata(&b.Blocker),
	)
	if src == domain.RequestBlockSourceReview && rev.review != nil {
		return formatReviewBlockerSummary(d, b, rev.review, rev.reviewStale, secret)
	}
	text := formatLiveBlockerSummary(b, d.CardTitles, secret)
	if !rev.hasFreshSource && rev.unverifiedNote != "" {
		text += " · актуальность относительно ревью не подтверждена (" + rev.unverifiedNote + ")"
	}
	return text
}

func appendAcceptanceStatusSection(lines []styledLine, d *RequestAcceptanceDetail, width int, secret string) []styledLine {
	lines = append(lines, styledLine{})
	lines = appendIndentedWrapped(lines, " ", "Текущее состояние и блокировки:", width, ansiBoldCyn, secret)
	if !d.hasUsableMetrics() {
		errText := d.MetricsAcceptanceError
		if errText == "" {
			errText = d.MetricsError
		}
		if errText == "" {
			errText = "данные запроса недоступны"
		}
		lines = appendIndentedWrapped(lines, "  ! ", "Не удалось загрузить данные приёмки и помощи (stats request): "+errText, width, ansiRed, secret)
		lines = appendIndentedWrapped(lines, "    ", "Отсутствие данных не означает 0 возвратов, отсутствие блокировок или отсутствие помощи/external_completion. Нажмите r для повтора; раздел финального ревью ниже загружается независимо.", width, ansiDim, secret)
		return lines
	}

	m := d.Metrics
	blockedCount := max(m.Live.Counts.BlockedAssignments, len(m.Live.Blocked))
	openDecisions := max(m.Live.Counts.WaitingForOwnerDecisions, len(m.Live.WaitingForOwner))

	if blockedCount > 0 {
		msg := fmt.Sprintf("Запрос заблокирован в Artel (состояние: %s · активных блокировок: %d · открытых решений: %d)",
			requestStateRU(m.Flow.State), blockedCount, openDecisions)
		lines = appendIndentedWrapped(lines, "  ! ", msg, width, ansiBoldRed, secret)
		for _, b := range m.Live.Blocked {
			lines = appendIndentedWrapped(lines, "  • ", "Блокировка "+formatAcceptanceBlockerSummary(d, b, secret), width, ansiRed, secret)
		}
	} else {
		style := ""
		if m.Flow.State == "done" && !d.MetricsStale && !d.finalPending() && openDecisions == 0 {
			style = ansiGreen
		} else if openDecisions > 0 {
			style = ansiYellow
		}
		msg := fmt.Sprintf("Состояние в Artel: %s · активных блокировок: 0 · открытых решений: %d",
			requestStateRU(m.Flow.State), openDecisions)
		lines = appendIndentedWrapped(lines, "  ", msg, width, style, secret)
	}

	if !domain.IsRequestClosed(m.Flow.State) {
		lines = appendIndentedWrapped(lines, "  ", fmt.Sprintf("Запрос не завершён (%s): показатели приёмки и автономности предварительные (на момент снимка).", requestStateRU(m.Flow.State)), width, ansiYellow, secret)
	}
	if blockedCount > 0 && m.ExternalCompletion != nil {
		lines = appendIndentedWrapped(lines, "  ! ", "Зафиксирована доводка вне Artel (external_completion), но запрос остаётся заблокированным: запись не снимает блокировку и не доказывает поставку или автономную приёмку.", width, ansiBoldYel, secret)
	}
	return lines
}

type reopenAggregate struct {
	known             bool
	loading           bool
	totalReopens      int
	totalOther        int
	postReviewReturns int
	reason            string
}

func setReopenReason(agg *reopenAggregate, reason string) {
	agg.known = false
	if agg.reason == "" {
		agg.reason = reason
	}
}

func accumulateCandidateReopen(agg *reopenAggregate, c store.RequestCardSummary, reopens map[string]CardReopenInfo) {
	cardPost := cardPostReviewReturns(c)
	info, ok := reopens[c.CardID]
	if !ok || !info.Loaded {
		if info.Error != "" {
			setReopenReason(agg, "ошибка загрузки переходов")
		} else {
			setReopenReason(agg, "переходы не загружены")
		}
		return
	}
	agg.totalReopens += info.Reopens
	agg.totalOther += info.OtherPostReview
	switch {
	case info.Stale:
		setReopenReason(agg, "ошибка обновления переходов")
	case info.Clipped:
		setReopenReason(agg, "часть истории переходов усечена")
	case info.Reopens+info.OtherPostReview != cardPost:
		setReopenReason(agg, "снимок переходов расходится со stats request")
	}
}

func summarizeAcceptanceReopens(d *RequestAcceptanceDetail) reopenAggregate {
	m := d.Metrics
	postReview := max(0, m.Quality.ReworkReturns-m.Quality.ReviewReturns)
	if d.MetricsCardsError != "" {
		return reopenAggregate{postReviewReturns: postReview, reason: "разбивка карточек недоступна"}
	}
	var candidates []store.RequestCardSummary
	sumCardPost := 0
	for _, c := range m.Cards {
		cardPost := cardPostReviewReturns(c)
		sumCardPost += cardPost
		if cardPost > 0 {
			candidates = append(candidates, c)
		}
	}
	if len(candidates) == 0 {
		if postReview > 0 {
			return reopenAggregate{postReviewReturns: postReview, reason: "счётчики карточек расходятся со сводкой запроса"}
		}
		return reopenAggregate{known: true, postReviewReturns: 0}
	}
	if !d.Loaded && !d.TransitionsLoaded {
		return reopenAggregate{loading: true, postReviewReturns: postReview}
	}
	agg := reopenAggregate{known: true, postReviewReturns: postReview}
	if sumCardPost != postReview {
		setReopenReason(&agg, "счётчики карточек расходятся со сводкой запроса")
	}
	if d.TransitionsCapped {
		setReopenReason(&agg, "превышен лимит чтения переходов карточек")
	}
	for _, c := range candidates {
		accumulateCandidateReopen(&agg, c, d.CardReopens)
	}
	return agg
}

func formatReopenAggregateLine(agg reopenAggregate) string {
	switch {
	case agg.loading:
		return fmt.Sprintf("Переоткрытия (из «готова»): загрузка… (возвратов после ревью: %d)", agg.postReviewReturns)
	case agg.known:
		line := fmt.Sprintf("Переоткрытия (из «готова»): %d", agg.totalReopens)
		if agg.totalOther > 0 {
			line += fmt.Sprintf(" · возвратов после ревью из др. стадий: %d", agg.totalOther)
		}
		return line
	default:
		reason := agg.reason
		if reason == "" {
			reason = "переходы недоступны"
		}
		line := fmt.Sprintf("Переоткрытия (из «готова»): н/д (возвратов после ревью всего: %d; %s)", agg.postReviewReturns, reason)
		if agg.totalReopens > 0 {
			line += fmt.Sprintf(" · подтв. не менее %d", agg.totalReopens)
		}
		return line
	}
}

func formatIncompleteCardReopen(reopens, postRev int, reason string) string {
	if reopens > 0 {
		return fmt.Sprintf("н/д, подтв. ≥%d (%s; после ревью: %d)", reopens, reason, postRev)
	}
	return fmt.Sprintf("н/д (%s; после ревью: %d)", reason, postRev)
}

func formatCardReopenCountText(d *RequestAcceptanceDetail, c store.RequestCardSummary) string {
	postRev := cardPostReviewReturns(c)
	if postRev == 0 {
		return "0"
	}
	if !d.Loaded && !d.TransitionsLoaded {
		return fmt.Sprintf("загрузка… (после ревью: %d)", postRev)
	}
	info, ok := d.CardReopens[c.CardID]
	if !ok || !info.Loaded {
		return fmt.Sprintf("н/д (возвратов после ревью: %d)", postRev)
	}
	switch {
	case info.Stale:
		return formatIncompleteCardReopen(info.Reopens, postRev, "переходы устарели")
	case info.Clipped:
		return formatIncompleteCardReopen(info.Reopens, postRev, "история усечена")
	case info.Reopens+info.OtherPostReview != postRev:
		return formatIncompleteCardReopen(info.Reopens, postRev, "расхождение переходов со stats request")
	}
	if info.OtherPostReview > 0 {
		return fmt.Sprintf("%d (из др. стадий: %d)", info.Reopens, info.OtherPostReview)
	}
	return fmt.Sprintf("%d", info.Reopens)
}

func appendAcceptanceCardsSection(lines []styledLine, d *RequestAcceptanceDetail, width int, secret string) []styledLine {
	m := d.Metrics
	q := m.Quality
	lines = append(lines, styledLine{})
	lines = appendIndentedWrapped(lines, " ", "Приёмка карточек (отдельно от финального revmux):", width, ansiBoldCyn, secret)

	var firstTry string
	if q.ReviewedCompletedCards > 0 {
		firstTry = fmt.Sprintf("%d/%d", q.FirstPassAcceptedCards, q.ReviewedCompletedCards)
		if q.FirstPassAcceptanceRate != nil {
			firstTry += fmt.Sprintf(" (%.1f%%)", *q.FirstPassAcceptanceRate*100.0)
		}
	} else {
		firstTry = "— (0 завершённых с этапом ревью)"
	}
	summary := fmt.Sprintf("Приняты с 1-го раза: %s · готово карточек: %d", firstTry, q.CompletedCards)
	if q.UnreviewedCompletedCards > 0 {
		summary += fmt.Sprintf(" (без этапа ревью: %d)", q.UnreviewedCompletedCards)
	}
	if m.Flow.CardsBacklog.Total > 0 {
		summary += fmt.Sprintf(" · открыто: %d", m.Flow.CardsBacklog.Total)
	}
	unknownCards := m.Flow.CardsCompletedUnknownTime + m.Flow.CardsBacklog.UnknownExistenceCards
	if unknownCards > 0 {
		summary += fmt.Sprintf(" · неизв. время/данные карточек: %d", unknownCards)
	}
	lines = appendIndentedWrapped(lines, "  ", summary, width, "", secret)

	retLine := fmt.Sprintf("Отправок на ревью: %d · возвратов с ревью: %d · всего возвратов в разработку: %d",
		q.ReviewSubmissions, q.ReviewReturns, q.ReworkReturns)
	if q.AvgIterationsPerReviewedCard != nil {
		retLine += fmt.Sprintf(" · ср. итераций ревью: %.2f", *q.AvgIterationsPerReviewedCard)
	}
	lines = appendIndentedWrapped(lines, "  ", retLine, width, "", secret)

	agg := summarizeAcceptanceReopens(d)
	reopenStyle := ""
	if !agg.known && !agg.loading {
		reopenStyle = ansiYellow
	} else if agg.totalReopens > 0 {
		reopenStyle = ansiYellow
	}
	lines = appendIndentedWrapped(lines, "  ", formatReopenAggregateLine(agg), width, reopenStyle, secret)

	return appendAcceptanceCardBreakdown(lines, d, width, secret)
}

func appendAcceptanceCardBreakdown(lines []styledLine, d *RequestAcceptanceDetail, width int, secret string) []styledLine {
	if d.MetricsCardsError != "" {
		return appendIndentedWrapped(lines, "  ! ", "Разбивка по карточкам недоступна: "+d.MetricsCardsError, width, ansiYellow, secret)
	}
	cards := d.Metrics.Cards
	if len(cards) == 0 {
		return appendIndentedWrapped(lines, "  ", "Карточек по запросу пока нет.", width, ansiDim, secret)
	}
	if d.CardsError != "" && len(d.CardTitles) == 0 {
		lines = appendIndentedWrapped(lines, "  ! ", "Названия карточек недоступны ("+d.CardsError+") — показаны короткие ID.", width, ansiYellow, secret)
	} else if d.CardsClipped {
		lines = appendIndentedWrapped(lines, "  ", "Часть названий карточек усечена окном чтения.", width, ansiDim, secret)
	}
	affected := 0
	for _, c := range cards {
		if c.Quality.ReviewReturns == 0 && c.Quality.ReworkReturns == 0 && c.Quality.LifetimeReworkReturns == 0 {
			continue
		}
		affected++
		name := cardDisplayName(c.CardID, d.CardTitles, secret)
		row := fmt.Sprintf("%s [%s]: возвратов с ревью %d · переоткрытий %s · всего возвратов в разработку %d · отправок на ревью %d",
			name, cardStageRU(c.State), c.Quality.ReviewReturns,
			formatCardReopenCountText(d, c), c.Quality.ReworkReturns, c.Quality.ReviewSubmissions)
		lines = appendIndentedWrapped(lines, "  • ", row, width, ansiYellow, secret)
	}
	if affected == 0 {
		lines = appendIndentedWrapped(lines, "  ", "Карточек с возвратами с ревью или переоткрытиями нет.", width, ansiDim, secret)
	}
	return lines
}

func latestReviewRound(rounds []store.RequestReviewRoundMetrics) (store.RequestReviewRoundMetrics, bool) {
	if len(rounds) == 0 {
		return store.RequestReviewRoundMetrics{}, false
	}
	latest := rounds[0]
	for _, rd := range rounds[1:] {
		if rd.Round > latest.Round {
			latest = rd
		}
	}
	return latest, true
}

func parseReviewAnchorTime(rd store.RequestReviewRoundMetrics) (time.Time, bool) {
	for _, raw := range []string{rd.CreatedAt, derefString(rd.StartedAt), derefString(rd.FinishedAt)} {
		if raw == "" {
			continue
		}
		if t, err := time.Parse(time.RFC3339Nano, raw); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

func acceptanceRequestClosureTime(d *RequestAcceptanceDetail) (time.Time, bool) {
	if !d.hasUsableMetrics() || d.Metrics.Flow.State != "done" {
		return time.Time{}, false
	}
	for _, raw := range []string{derefString(d.Metrics.Flow.CompletedAt), d.RequestCompletedAt} {
		if raw == "" {
			continue
		}
		if t, ok := parseRFC3339Time(raw); ok {
			return t, true
		}
	}
	return time.Time{}, false
}

func acceptanceOpenCardsCount(d *RequestAcceptanceDetail) int {
	m := d.Metrics
	openCards := m.Flow.CardsBacklog.Total
	if d.MetricsCardsError == "" {
		openInCards := 0
		for _, c := range m.Cards {
			if c.State != "done" {
				openInCards++
			}
		}
		openCards = max(openCards, openInCards)
	}
	return openCards
}

func acceptanceReviewFlowUnfinishedCards(d *RequestAcceptanceDetail) (unfinished int, uncertain string) {
	if acceptanceOpenCardsCount(d) == 0 {
		return 0, ""
	}
	if d.MetricsCardsError != "" || !d.CardsLoaded || d.CardsError != "" || d.CardsStale || d.CardsClipped {
		return 0, "статус приёмки карточек не подтверждён"
	}
	m := d.Metrics
	metricsByID := make(map[string]store.RequestCardSummary, len(m.Cards))
	memo := make(map[string]bool, len(d.Cards))
	nonDoneMetrics := 0
	for _, c := range m.Cards {
		metricsByID[c.CardID] = c
		card, ok := d.Cards[c.CardID]
		if !ok || card.State != c.State {
			return 0, "данные карточек расходятся со stats request"
		}
		if c.State == "done" {
			continue
		}
		nonDoneMetrics++
		visiting := make(map[string]bool)
		if !cardAcceptanceValid(c.CardID, d.Cards, memo, visiting) {
			unfinished++
		}
	}
	for id, card := range d.Cards {
		if _, ok := metricsByID[id]; !ok && card.State != "done" {
			return 0, "данные карточек расходятся со stats request"
		}
	}
	if m.Flow.CardsBacklog.Total > nonDoneMetrics {
		unfinished += m.Flow.CardsBacklog.Total - nonDoneMetrics
	}
	return unfinished, ""
}

func revmuxPassedCardCompletionActivity(d *RequestAcceptanceDetail, anchor time.Time) (activity string, closureMatched bool) {
	if d.MetricsCardsError != "" {
		return "", false
	}
	isReviewFlow := d.ProtocolVersion == domain.RequestProtocolReviewFlow
	closedAt, hasClosedAt := acceptanceRequestClosureTime(d)
	for _, c := range d.Metrics.Cards {
		if c.CompletedAt == nil || *c.CompletedAt == "" {
			continue
		}
		t, err := time.Parse(time.RFC3339Nano, *c.CompletedAt)
		if err != nil || !t.After(anchor) {
			continue
		}
		if isReviewFlow && hasClosedAt && t.Equal(closedAt) {
			closureMatched = true
			continue
		}
		return "карточки принимались/обновлялись после запуска раунда", closureMatched
	}
	return "", closureMatched
}

func revmuxPassedAcceptedAtActivity(d *RequestAcceptanceDetail, anchor time.Time) string {
	if d.ProtocolVersion != domain.RequestProtocolReviewFlow {
		return ""
	}
	for _, card := range d.Cards {
		if card.Acceptance == nil || card.Acceptance.AcceptedAt == "" {
			continue
		}
		if t, ok := parseRFC3339Time(card.Acceptance.AcceptedAt); ok && t.After(anchor) {
			return "карточки принимались/обновлялись после запуска раунда"
		}
	}
	return ""
}

func revmuxPassedPostRoundActivity(d *RequestAcceptanceDetail, anchor time.Time) (activity string, closureMatched bool) {
	act, closureMatched := revmuxPassedCardCompletionActivity(d, anchor)
	if act != "" {
		return act, closureMatched
	}
	if act := revmuxPassedAcceptedAtActivity(d, anchor); act != "" {
		return act, closureMatched
	}
	for _, info := range d.CardReopens {
		if !info.Loaded || info.LatestTransitionAt == "" {
			continue
		}
		if t, err := time.Parse(time.RFC3339Nano, info.LatestTransitionAt); err == nil && t.After(anchor) {
			return "переходы карточек зафиксированы после запуска раунда", closureMatched
		}
	}
	return "", closureMatched
}

func acceptanceProtocolUncertainty(d *RequestAcceptanceDetail, anchor time.Time, hasAnchor bool) string {
	if !d.RequestLoaded && d.RequestError != "" {
		if acceptanceOpenCardsCount(d) > 0 {
			return "протокол запроса не загружен"
		}
		if hasAnchor {
			if act, _ := revmuxPassedPostRoundActivity(d, anchor); act != "" {
				return "протокол запроса не загружен"
			}
		}
		return ""
	}
	if !domain.SupportedRequestProtocol(d.ProtocolVersion) {
		return "неподдерживаемый протокол запроса"
	}
	return ""
}

func acceptanceClosureCardsMissing(d *RequestAcceptanceDetail) bool {
	return len(d.Metrics.Cards) > 0 &&
		(!d.CardsLoaded || d.CardsError != "" || d.CardsStale || d.CardsClipped || len(d.Cards) < len(d.Metrics.Cards))
}

func acceptanceUnfinishedCards(d *RequestAcceptanceDetail) (int, string) {
	if d.ProtocolVersion == domain.RequestProtocolReviewFlow {
		return acceptanceReviewFlowUnfinishedCards(d)
	}
	return acceptanceOpenCardsCount(d), ""
}

func classifyPassedRevmuxChronology(d *RequestAcceptanceDetail, latest store.RequestReviewRoundMetrics) (outdated, uncertain string) {
	if !d.hasUsableMetrics() {
		return "", ""
	}
	anchor, hasAnchor := parseReviewAnchorTime(latest)
	if protoUncertain := acceptanceProtocolUncertainty(d, anchor, hasAnchor); protoUncertain != "" {
		return "", protoUncertain
	}
	if hasAnchor {
		act, closureMatched := revmuxPassedPostRoundActivity(d, anchor)
		if act != "" {
			return act, ""
		}
		if closureMatched && acceptanceClosureCardsMissing(d) {
			return "", "данные карточек не подтверждены"
		}
	}
	openCards, cardUncertain := acceptanceUnfinishedCards(d)
	if cardUncertain != "" {
		return "", cardUncertain
	}
	if openCards == 0 {
		return "", ""
	}
	metricsAsOf, hasMetricsAsOf := parseRFC3339Time(d.Metrics.Window.AsOf)
	if !hasAnchor || !hasMetricsAsOf {
		return "", "время снимка stats request или запуска раунда неизвестно"
	}
	if !metricsAsOf.After(anchor) {
		return "", "снимок stats request снят не позже запуска раунда"
	}
	return fmt.Sprintf("есть незавершённые карточки: %d", openCards), ""
}

func formatPassedRevmuxOutcome(
	d *RequestAcceptanceDetail,
	rev *store.RequestReviewsMetricsReport,
	latest store.RequestReviewRoundMetrics,
	prof, gating, staleNote string,
	stale bool,
) (string, string) {
	if latest.GatePassed == nil || !*latest.GatePassed {
		return fmt.Sprintf("пройдено, но gate не подтверждён (раунд %d из %d, профиль %s%s)",
			latest.Round, rev.Revmux.TotalRounds, prof, staleNote), ansiYellow
	}
	if d.hasUsableMetrics() && d.Metrics.Flow.State != rev.RequestState {
		return fmt.Sprintf("последний записанный раунд %d из %d (профиль %s): пройдено (блок. замечаний: %s); снимки stats request и stats reviews расходятся по состоянию запроса — применимость к текущим версиям карточек и ревизии не подтверждена%s",
			latest.Round, rev.Revmux.TotalRounds, prof, gating, staleNote), ansiYellow
	}
	if rev.RequestState == domain.RequestClosedExternal {
		return fmt.Sprintf("последний записанный раунд %d из %d (профиль %s): пройдено (блок. замечаний: %s) · запрос закрыт владельцем после внешнего завершения%s",
			latest.Round, rev.Revmux.TotalRounds, prof, gating, staleNote), ansiYellow
	}
	if rev.RequestState == domain.RequestPlanRejected {
		return fmt.Sprintf("последний записанный раунд %d из %d (профиль %s): пройдено (блок. замечаний: %s) · запрос отклонён владельцем на согласовании плана%s",
			latest.Round, rev.Revmux.TotalRounds, prof, gating, staleNote), ansiYellow
	}
	outdated, uncertain := classifyPassedRevmuxChronology(d, latest)
	if outdated != "" {
		return fmt.Sprintf("последний записанный раунд %d из %d (профиль %s): пройдено, но раунд устарел (%s) — применимость к текущим версиям карточек и ревизии не подтверждена%s",
			latest.Round, rev.Revmux.TotalRounds, prof, outdated, staleNote), ansiYellow
	}
	if uncertain != "" {
		detail := uncertain
		if rev.RequestState != "done" {
			detail += "; запрос не завершён"
		}
		return fmt.Sprintf("последний записанный раунд %d из %d (профиль %s): пройдено (блок. замечаний: %s); актуальность не подтверждена (%s)%s",
			latest.Round, rev.Revmux.TotalRounds, prof, gating, detail, staleNote), ansiYellow
	}
	if rev.RequestState != "done" {
		return fmt.Sprintf("последний записанный раунд %d из %d (профиль %s): пройдено (блок. замечаний: %s); запрос не завершён — применимость к текущим версиям карточек и ревизии не подтверждена до закрытия%s",
			latest.Round, rev.Revmux.TotalRounds, prof, gating, staleNote), ansiYellow
	}
	text := fmt.Sprintf("пройден (раунд %d из %d, профиль %s, блок. замечаний: %s%s)",
		latest.Round, rev.Revmux.TotalRounds, prof, gating, staleNote)
	if stale || d.MetricsStale {
		return text, ansiYellow
	}
	return text, ansiGreen
}

func formatTerminalRevmuxOutcome(
	d *RequestAcceptanceDetail,
	rev *store.RequestReviewsMetricsReport,
	latest store.RequestReviewRoundMetrics,
	prof, gating, staleNote string,
	stale bool,
) (string, string) {
	totalRounds := rev.Revmux.TotalRounds
	switch latest.State {
	case domain.RequestReviewPassed:
		return formatPassedRevmuxOutcome(d, rev, latest, prof, gating, staleNote, stale)
	case domain.RequestReviewFailed:
		return fmt.Sprintf("не пройден — есть блокирующие замечания (раунд %d из %d, профиль %s, блок. замечаний: %s%s)",
			latest.Round, totalRounds, prof, gating, staleNote), ansiRed
	case domain.RequestReviewDegraded:
		extra := ""
		if latest.Sources != nil {
			extra = fmt.Sprintf(", источники %d/%d, дегр. %d", latest.Sources.Reported, latest.Sources.Expected, latest.Sources.DegradedCount)
		}
		return fmt.Sprintf("не пройден — неполный отчёт источников (раунд %d из %d, профиль %s%s%s)",
			latest.Round, totalRounds, prof, extra, staleNote), ansiYellow
	case domain.RequestReviewError:
		extra := ""
		if latest.ExitCode != nil {
			extra = fmt.Sprintf(", код %d", *latest.ExitCode)
		}
		return fmt.Sprintf("ошибка выполнения (раунд %d из %d, профиль %s%s%s)",
			latest.Round, totalRounds, prof, extra, staleNote), ansiRed
	case domain.RequestReviewInterrupted:
		return fmt.Sprintf("прерван (раунд %d из %d, профиль %s%s)",
			latest.Round, totalRounds, prof, staleNote), ansiYellow
	default:
		return fmt.Sprintf("состояние %s (раунд %d из %d%s)",
			reviewStateRU(latest.State), latest.Round, totalRounds, staleNote), ansiYellow
	}
}

func formatFinalRevmuxOutcome(d *RequestAcceptanceDetail, rev *store.RequestReviewsMetricsReport, stale bool, secret string) (string, string) {
	if integrityErr := validateReviewRoundsIntegrity(rev); integrityErr != "" {
		return fmt.Sprintf("н/д (%s — итог revmux не подтверждён)", integrityErr), ansiYellow
	}
	if rev.Revmux.TotalRounds == 0 {
		if !rev.ReviewRequired {
			return "не требовался (раундов: 0; приёмка на уровне карточек и закрытия координатором)", ansiDim
		}
		if rev.RequestState == "done" {
			return "н/д (раундов: 0 при завершённом запросе с обязательным revmux)", ansiYellow
		}
		return "ещё не запускался (раундов: 0)", ansiDim
	}

	latest, _ := latestReviewRound(rev.Rounds)
	prof := SanitizeInline(RedactSecret(latest.Profile, secret))
	if prof == "" {
		prof = "—"
	}
	gating := "н/д"
	if latest.GatingCount != nil {
		gating = fmt.Sprintf("%d", *latest.GatingCount)
	}
	staleNote := ""
	if stale {
		staleNote = " · прежние данные"
	}

	if rev.Revmux.ActiveRounds > 0 || latest.State == domain.RequestReviewPending || latest.State == domain.RequestReviewRunning {
		return fmt.Sprintf("выполняется / в очереди (раунд %d из %d, профиль %s, акт. раундов: %d%s)",
			latest.Round, rev.Revmux.TotalRounds, prof, rev.Revmux.ActiveRounds, staleNote), ansiYellow
	}
	return formatTerminalRevmuxOutcome(d, rev, latest, prof, gating, staleNote, stale)
}

func appendAcceptanceFinalReviewSection(lines []styledLine, d *RequestAcceptanceDetail, width int, secret string) []styledLine {
	lines = append(lines, styledLine{})
	lines = appendIndentedWrapped(lines, " ", "Финальное ревью запроса (отдельно от приёмки карточек):", width, ansiBoldCyn, secret)

	if d.Reviews == nil {
		if d.ReviewsError != "" {
			lines = appendIndentedWrapped(lines, "  ! ", "Не удалось загрузить итог финального ревью (stats reviews): "+d.ReviewsError, width, ansiRed, secret)
			lines = appendIndentedWrapped(lines, "    ", "Статус итогового revmux неизвестен (не считать пройденным или не требующимся). Нажмите r для повтора.", width, ansiDim, secret)
			return lines
		}
		return appendIndentedWrapped(lines, "  ", "Загрузка данных финального ревью…", width, ansiYellow, secret)
	}

	rev := d.Reviews
	modeLine := "Режим ревью: coordinator (обязательный revmux не требуется)"
	if rev.ReviewRequired {
		modeLine = "Режим ревью: обязательный revmux"
	}
	lines = appendIndentedWrapped(lines, "  ", modeLine, width, ansiCyan, secret)

	outcomeText, outcomeStyle := formatFinalRevmuxOutcome(d, rev, d.ReviewsStale, secret)
	prefix := "Итоговый revmux: "
	if !rev.ReviewRequired && rev.Revmux.TotalRounds > 0 {
		prefix = "Итоговый revmux (не обязателен по режиму): "
	}
	lines = appendIndentedWrapped(lines, "  ", prefix+outcomeText, width, outcomeStyle, secret)

	for _, rd := range rev.Rounds {
		prof := SanitizeInline(RedactSecret(rd.Profile, secret))
		if prof == "" {
			prof = "—"
		}
		meta := prof
		if rd.Cycle > 1 {
			meta = fmt.Sprintf("цикл %d, %s", rd.Cycle, meta)
		}
		if rd.RetryOf != nil && *rd.RetryOf != "" {
			meta += ", повтор"
		}
		gating := "н/д"
		if rd.GatingCount != nil {
			gating = fmt.Sprintf("%d", *rd.GatingCount)
		}
		line := fmt.Sprintf("Раунд %d (%s): %s · блок. замечаний: %s",
			rd.Round, meta, reviewStateRU(rd.State), gating)
		if rd.HeadRevision != "" {
			line += " · ревизия " + ShortID(rd.HeadRevision)
		}
		lines = appendIndentedWrapped(lines, "  • ", line, width, reviewRoundStyle(rd.State), secret)
	}
	return lines
}

func formatAcceptanceAutonomySummary(d *RequestAcceptanceDetail) (string, string) {
	m := d.Metrics
	if m.Flow.State == domain.RequestClosedExternal {
		return "Автономная приёмка: н/д (закрыт владельцем после внешнего завершения)", ansiDim
	}
	if m.Flow.State == domain.RequestPlanRejected {
		return "Автономная приёмка: н/д (отклонён владельцем на согласовании плана)", ansiDim
	}
	a := m.Autonomy
	var caveats []string
	if d.MetricsStale || d.ReviewsStale || d.finalPending() || acceptanceSnapshotsDisagree(d) {
		caveats = append(caveats, "снимок устарел или обновляется — автономная приёмка не подтверждена")
	}
	if d.Reviews == nil {
		caveats = append(caveats, "итог финального ревью неизвестен")
	}
	if m.ExternalCompletion != nil {
		caveats = append(caveats, "зафиксирована внешняя доводка external_completion — не считать автономной поставкой")
	}

	if m.Flow.State != "done" {
		base := "Завершён без зарегистрированной помощи (в Artel): н/д (запрос не завершён)"
		if len(caveats) > 0 {
			base += " · " + strings.Join(caveats, "; ")
		}
		return base, ansiYellow
	}
	if a.CompletedWithoutRecordedOwnerHelp == nil {
		base := "Завершён без зарегистрированной помощи (в Artel): н/д (нет данных итогового флага)"
		if len(caveats) > 0 {
			base += " · " + strings.Join(caveats, "; ")
		}
		return base, ansiYellow
	}

	if *a.CompletedWithoutRecordedOwnerHelp {
		base := fmt.Sprintf("Завершён без зарегистрированной помощи (в Artel): да (без решений: %s, без подтв. снятий блокировки: %s; внешнее участие вне Artel не исключается)",
			boolRU(a.DecisionFree), boolRU(a.ConfirmedRecoveryFree))
		if len(caveats) > 0 {
			return base + " · " + strings.Join(caveats, "; "), ansiYellow
		}
		return base, ansiGreen
	}

	base := fmt.Sprintf("Завершён без зарегистрированной помощи (в Artel): нет (без решений: %s, без подтв. снятий блокировки: %s)",
		boolRU(a.DecisionFree), boolRU(a.ConfirmedRecoveryFree))
	if len(caveats) > 0 {
		base += " · " + strings.Join(caveats, "; ")
	}
	return base, ansiYellow
}

func appendAcceptanceDecisionsList(lines []styledLine, d *RequestAcceptanceDetail, width int, secret string) []styledLine {
	m := d.Metrics
	a := m.Autonomy
	if !acceptanceNeedsDecisions(m) {
		return lines
	}
	if !d.DecisionsLoaded {
		switch {
		case !d.Loaded:
			lines = appendIndentedWrapped(lines, "  ", "Загрузка списка решений…", width, ansiDim, secret)
		case d.DecisionsError != "":
			lines = appendIndentedWrapped(lines, "  ! ", "Список решений недоступен: "+d.DecisionsError+" (счётчики выше сохранены из stats request).", width, ansiYellow, secret)
		default:
			lines = appendIndentedWrapped(lines, "  ", "Список решений не загружен (счётчики выше сохранены из stats request).", width, ansiYellow, secret)
		}
		for _, w := range m.Live.WaitingForOwner {
			el := w.ElapsedMS
			row := fmt.Sprintf("[ждёт ответа] решение %s · автор: %s · ожидание %s",
				ShortID(w.DecisionID), roleLabelRU(w.Author), FormatReportDurationMS(&el))
			lines = appendIndentedWrapped(lines, "  • ", row, width, ansiYellow, secret)
		}
		return lines
	}
	for _, dec := range d.Decisions {
		status := "ждёт ответа"
		style := ansiYellow
		if strings.TrimSpace(dec.Choice) != "" {
			status = "ответ записан с правами владельца"
			style = ""
		}
		scope := SanitizeInline(RedactSecret(dec.Scope, secret))
		q := SanitizeInline(RedactSecret(dec.Question, secret))
		label := q
		if scope != "" && q != "" {
			label = scope + ": " + q
		} else if scope != "" {
			label = scope
		}
		if label == "" {
			label = "решение " + ShortID(dec.ID)
		}
		row := fmt.Sprintf("[%s] %s (автор: %s)", status, Truncate(label, 96), roleLabelRU(dec.Author))
		lines = appendIndentedWrapped(lines, "  • ", row, width, style, secret)
	}
	if d.DecisionsClipped {
		lines = appendIndentedWrapped(lines, "  ", "Часть истории решений усечена окном чтения (полные счётчики приведены выше).", width, ansiDim, secret)
	}
	if len(d.Decisions) == 0 && (a.OwnerDecisionsAsked > 0 || a.OwnerDecisionsOpenAtEnd > 0) {
		lines = appendIndentedWrapped(lines, "  ", "Записи решений не найдены в текущем окне истории (счётчики выше взяты из stats request).", width, ansiDim, secret)
	}
	return lines
}

func appendAcceptanceRecoveryLocations(lines []styledLine, d *RequestAcceptanceDetail, width int, secret string) []styledLine {
	if d.MetricsAgentsError != "" {
		return appendIndentedWrapped(lines, "  ! ", "Разбивка повторов и восстановлений по агентам недоступна: "+d.MetricsAgentsError+" (сводка запроса выше сохранена).", width, ansiYellow, secret)
	}
	for _, g := range d.Metrics.Agents {
		r := g.Reliability
		if r.AutomaticSetupRetries == 0 && r.AutomaticSetupRequeues == 0 && r.ConfirmedOwnerUnblocks == 0 && r.BlockedTurns == 0 {
			continue
		}
		row := fmt.Sprintf("[%s] адаптер: %s · профиль: %s · модель: %s — автоповт. %d · автоперепост. %d · подтв. разблок. владельцем %d · заблок. ходов %d",
			agentGroupRoleBadgeRU(g.Key.Role),
			formatAgentOptAttr(g.Key.Adapter, secret),
			formatAgentOptAttr(g.Key.ProfileKey, secret),
			formatAgentOptAttr(g.Key.ConfiguredModel, secret),
			r.AutomaticSetupRetries, r.AutomaticSetupRequeues, r.ConfirmedOwnerUnblocks, r.BlockedTurns,
		)
		lines = appendIndentedWrapped(lines, "  • ", row, width, ansiDim, secret)
	}
	return lines
}

func appendAcceptanceHelpSection(lines []styledLine, d *RequestAcceptanceDetail, width int, secret string) []styledLine {
	m := d.Metrics
	a := m.Autonomy
	r := m.Reliability
	lines = append(lines, styledLine{})
	lines = appendIndentedWrapped(lines, " ", "Решения, сообщения и восстановления (права владельца не доказывают участие человека):", width, ansiBoldCyn, secret)

	autText, autStyle := formatAcceptanceAutonomySummary(d)
	lines = appendIndentedWrapped(lines, "  ", autText, width, autStyle, secret)

	decWait := m.Waits.OwnerDecisionWaitMS
	decLine := fmt.Sprintf("Решения с правами владельца: запрошено %d · с ответом %d · открыто %d · ожидание %s",
		a.OwnerDecisionsAsked, a.OwnerDecisionsAnswered, a.OwnerDecisionsOpenAtEnd, FormatReportDurationMS(&decWait))
	lines = appendIndentedWrapped(lines, "  ", decLine, width, "", secret)
	if a.OwnerDecisionsAsked > 0 || a.OwnerDecisionsAnswered > 0 || a.OwnerDecisionsOpenAtEnd > 0 {
		lines = appendIndentedWrapped(lines, "    ", "Ответы на решения записываются токеном с правами владельца и не доказывают участие человека.", width, ansiDim, secret)
	}
	lines = appendAcceptanceDecisionsList(lines, d, width, secret)

	msgLine := fmt.Sprintf("Сообщения с правами владельца (канал): всего %d · подтв. снятий блокировки %d · прочих %d",
		a.OwnerMessages, a.ConfirmedOperationalRecoveries, a.OtherOwnerContactMessages)
	lines = appendIndentedWrapped(lines, "  ", msgLine, width, "", secret)

	unblkLine := fmt.Sprintf("Подтверждённые восстановления ходов ACP (с правами владельца): разблокировок ходов %d · повт. ходов после разблокировки %d",
		r.ConfirmedOwnerUnblocks, r.FollowUpAfterOwnerUnblock)
	lines = appendIndentedWrapped(lines, "  ", unblkLine, width, "", secret)

	waitLine := fmt.Sprintf("Ожидание блокировок: %s · объединение (решения ∪ блокировки): %s",
		formatBlockedDuration(m.Waits.BlockedMS, m.Waits.UnknownBlockIntervals),
		formatCombinedWaitDuration(m.Waits))
	lines = appendIndentedWrapped(lines, "  ", waitLine, width, "", secret)
	if a.OwnerMessages > 0 || r.ConfirmedOwnerUnblocks > 0 {
		lines = appendIndentedWrapped(lines, "    ", "Сообщения и снятия блокировки выполнены с правами владельца; это не доказывает участие человека.", width, ansiDim, secret)
	}

	autoLine := fmt.Sprintf("Автоматические повторы демона (отдельно от помощи владельца): автоповторы подготовки %d · автоперепостановки после перезапуска %d",
		r.AutomaticSetupRetries, r.AutomaticSetupRequeues)
	lines = appendIndentedWrapped(lines, "  ", autoLine, width, "", secret)
	if r.FollowUpTurnsAfterFailure > 0 || r.FollowUpAfterSetupRetry > 0 || r.FollowUpAfterAutoRequeue > 0 || r.FollowUpAfterOwnerUnblock > 0 {
		followLine := fmt.Sprintf("Повторные ходы после сбоя: всего %d (после автоповтора: %d, после автоперепостановки: %d, после разблокировки владельцем: %d)",
			r.FollowUpTurnsAfterFailure, r.FollowUpAfterSetupRetry, r.FollowUpAfterAutoRequeue, r.FollowUpAfterOwnerUnblock)
		lines = appendIndentedWrapped(lines, "  ", followLine, width, ansiDim, secret)
	}
	return appendAcceptanceRecoveryLocations(lines, d, width, secret)
}

func appendAcceptanceExternalCompletionSection(lines []styledLine, d *RequestAcceptanceDetail, width int, secret string) []styledLine {
	m := d.Metrics
	lines = append(lines, styledLine{})
	lines = appendIndentedWrapped(lines, " ", "Доводка вне Artel (external_completion; отдельно от состояния, блокировок и автономности):", width, ansiBoldCyn, secret)

	ec := m.ExternalCompletion
	if ec == nil {
		return appendIndentedWrapped(lines, "  ", "Статус записи: не зарегистрирована (отсутствие записи в Artel не доказывает отсутствие внешней помощи).", width, ansiDim, secret)
	}

	lines = appendIndentedWrapped(lines, "  ", "Статус записи: зарегистрирована (результат доведён вне Artel)", width, ansiYellow, secret)
	lines = appendIndentedWrapped(lines, "  ", "Заявленный SHA: "+SanitizeInline(RedactSecret(ec.Claimed.Revision, secret))+" (не проверен в Git и не доказывает поставку или приёмку)", width, "", secret)
	lines = appendIndentedWrapped(lines, "  ", "Заявленный источник помощи: "+assistanceSourceRU(ec.Claimed.AssistanceSource), width, "", secret)
	lines = appendIndentedWrapped(lines, "  ", "Время записи (сервер): "+SanitizeInline(RedactSecret(ec.Observed.RecordedAt, secret)), width, "", secret)
	lines = appendIndentedWrapped(lines, "  ", "Полномочия записи (сервер): "+SanitizeInline(RedactSecret(ec.Observed.RecordedByCredential, secret))+" (права владельца; участие человека не доказано)", width, ansiDim, secret)

	blockedCount := max(m.Live.Counts.BlockedAssignments, len(m.Live.Blocked))
	if !domain.IsRequestClosed(m.Flow.State) || blockedCount > 0 {
		warn := fmt.Sprintf("Запрос остаётся в состоянии «%s» (активных блокировок: %d): запись external_completion не закрывает запрос, не снимает блокировку и не является доказательством поставки или автономной приёмки.",
			requestStateRU(m.Flow.State), blockedCount)
		return appendIndentedWrapped(lines, "  ! ", warn, width, ansiBoldYel, secret)
	}
	return appendIndentedWrapped(lines, "  ", "Примечание: запись external_completion фиксирует заявление о доводке вне Artel и не является доказательством поставки или автономной приёмки.", width, ansiDim, secret)
}
