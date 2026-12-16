package tui

import (
	"fmt"
	"strings"

	"github.com/lllypuk/artel/internal/store"
)

func formatCardStageTimeMetric(m store.StageTimeMetric, present bool) string {
	if !present {
		return "н/д"
	}
	if m.TotalMS == nil {
		if m.UnknownCards > 0 {
			return "неизв."
		}
		return "н/д"
	}
	base := FormatReportDurationMS(m.TotalMS)
	if m.UnknownCards > 0 {
		return base + " (неполн.)"
	}
	return base
}

func formatCardDevEffort(e store.EffortMetric) string {
	var base string
	switch {
	case e.WallClockActiveMS == nil && e.UnknownDurationTurns > 0:
		base = fmt.Sprintf("неизв. (неизв. ход.: %d)", e.UnknownDurationTurns)
	case e.WallClockActiveMS == nil:
		base = "н/д"
	case e.UnknownDurationTurns > 0:
		base = fmt.Sprintf("%s (неполн., без %d ход.)", FormatReportDurationMS(e.WallClockActiveMS), e.UnknownDurationTurns)
	default:
		base = FormatReportDurationMS(e.WallClockActiveMS)
	}
	if e.TotalMS != nil && e.WallClockActiveMS != nil && *e.TotalMS > *e.WallClockActiveMS {
		base += fmt.Sprintf(" (сумма %s)", FormatReportDurationMS(e.TotalMS))
	}
	if e.OpenTurns > 0 {
		base += fmt.Sprintf(" (откр.: %d)", e.OpenTurns)
	}
	return base
}

func formatCardDevTokens(u store.UsageCounter) string {
	if u.Overflow {
		return fmt.Sprintf("переполн. (учтено %d/%d ход.)", u.ReportedTurns, u.TotalTurns)
	}
	if u.TotalTurns == 0 {
		return "— (0 ход.)"
	}
	if u.Total == nil {
		return fmt.Sprintf("неизв. (0/%d ход.)", u.TotalTurns)
	}
	if u.MissingTurns > 0 {
		return fmt.Sprintf("%d (неполн.: %d/%d ход.)", *u.Total, u.ReportedTurns, u.TotalTurns)
	}
	return fmt.Sprintf("%d (%d/%d ход.)", *u.Total, u.ReportedTurns, u.TotalTurns)
}

func appendIndentedWrappedKeyed(lines []styledLine, prefix, text string, width int, style, secret, key string) []styledLine {
	start := len(lines)
	lines = appendIndentedWrapped(lines, prefix, text, width, style, secret)
	for i := start; i < len(lines); i++ {
		lines[i].key = key
	}
	return lines
}

func appendCardCompareHeaderLines(d *CardCompareDetail, width int, secret string) []styledLine {
	hdr := fmt.Sprintf("СРАВНЕНИЕ КАРТОЧЕК — Запрос %s", ShortID(d.RequestID))
	if d.ProjectName != "" {
		hdr += " · Проект: " + SanitizeInline(RedactSecret(d.ProjectName, secret))
	}
	if d.hasUsableMetrics() {
		if d.Metrics.Flow.State != "" {
			hdr += " · " + requestStateRU(d.Metrics.Flow.State)
		}
		if clk := formatSnapshotClock(d.Metrics.Window.AsOf); clk != "" {
			hdr += " · Снимок: " + clk
		}
	}
	lines := appendIndentedWrapped(nil, " ", hdr, width, ansiBoldCyn, secret)
	if d.RequestGoal != "" {
		goal := SanitizeInline(RedactSecret(d.RequestGoal, secret))
		goalBudget := max(20, width-DisplayWidth(" Цель: "))
		lines = append(lines, styledLine{text: " Цель: " + Truncate(goal, goalBudget)})
	}
	return lines
}

func appendCardCompareWarnings(lines []styledLine, d *CardCompareDetail, width int, secret string) []styledLine {
	if d.MetricsStale && d.MetricsError != "" {
		msg := "Не удалось обновить агрегаты карточек: " + d.MetricsError
		if clk := formatSnapshotClock(d.Metrics.Window.AsOf); clk != "" {
			msg += " (показаны прежние данные от " + clk + ")"
		} else {
			msg += " (показаны прежние данные)"
		}
		lines = appendIndentedWrapped(lines, " ! ", msg, width, ansiYellow, secret)
	}
	if d.CardsError != "" {
		msg := "Не удалось загрузить названия карточек: " + d.CardsError + " (показаны ID карточек)"
		if len(d.CardTitles) > 0 {
			msg = "Не удалось обновить названия карточек: " + d.CardsError + " (показаны прежние названия)"
		}
		lines = appendIndentedWrapped(lines, " ! ", msg, width, ansiYellow, secret)
	} else if d.CardsClipped {
		lines = appendIndentedWrapped(lines, " ! ", "Список названий карточек ограничен окном чтения — для части карточек показаны ID.", width, ansiYellow, secret)
	}
	return lines
}

func renderCardCompareBody(s *State, cur *ViewFrame, width, bodyHeight int) []styledLine {
	if cur.CardCompare == nil {
		return []styledLine{{text: "  Нет выбранного запроса.", style: ansiDim}}
	}
	d := cur.CardCompare
	lines := appendCardCompareHeaderLines(d, width, s.Secret)
	if !d.Loaded && !d.hasUsableMetrics() {
		lines = append(lines, styledLine{}, styledLine{text: "  Загрузка сравнения карточек…", style: ansiYellow})
		return sliceCardCompareLines(lines, cur, bodyHeight)
	}
	if d.finalMetricsPending() {
		lines = appendIndentedWrapped(lines, " ! ", "Итоговые данные ещё подтверждаются. Обновить вручную — r.", width, ansiYellow, s.Secret)
	}
	if !d.hasUsableMetrics() {
		errText := d.MetricsError
		if errText == "" {
			errText = d.MetricsCardsError
		}
		if errText == "" {
			errText = "агрегаты карточек недоступны"
		}
		lines = append(lines, styledLine{})
		lines = appendIndentedWrapped(lines, " ! ", "Не удалось загрузить агрегаты карточек (stats request): "+errText, width, ansiRed, s.Secret)
		lines = appendIndentedWrapped(lines, "   ", "Нажмите r для повтора или Esc для возврата в «Время и ревью».", width, ansiDim, s.Secret)
		return sliceCardCompareLines(lines, cur, bodyHeight)
	}
	lines = appendCardCompareWarnings(lines, d, width, s.Secret)

	cards := d.Metrics.Cards
	leaders := computeCardCompareLeaders(cards, d.CardTitles, s.Secret)

	lines = append(lines, styledLine{})
	lines = appendIndentedWrapped(lines, " ",
		fmt.Sprintf("Лидеры разработчиков (карточек: %d; координатор и финальный revmux не распределяются по карточкам):", len(cards)),
		width, ansiBoldCyn, s.Secret)
	lines = appendIndentedWrapped(lines, "  ",
		fmt.Sprintf("Координатор (запрос целиком, не входит в карточки): активно %s · финальный revmux см. в «Время и ревью»",
			formatCardDevEffort(d.Metrics.Effort.Coordinator)),
		width, ansiDim, s.Secret)
	if len(cards) > 0 {
		lines = appendIndentedWrapped(lines, "  ", "Макс. акт. время разраб.: "+leaders.TimeLine, width, "", s.Secret)
		lines = appendIndentedWrapped(lines, "  ", "Макс. токены разраб.: "+leaders.TokenLine, width, "", s.Secret)
	}

	lines = append(lines, styledLine{}, styledLine{
		text:  fmt.Sprintf(" Карточки (%d):", len(cards)),
		style: ansiBoldCyn,
	})
	if len(cards) == 0 {
		lines = append(lines, styledLine{text: "  Карточек в запросе пока нет.", style: ansiDim})
		return sliceCardCompareLines(lines, cur, bodyHeight)
	}

	for i, card := range cards {
		lines = appendCardCompareEntry(lines, i, card, d, leaders, width, s.Secret)
	}
	return sliceCardCompareLines(lines, cur, bodyHeight)
}

func appendCardCompareEntry(
	lines []styledLine,
	idx int,
	card store.RequestCardSummary,
	d *CardCompareDetail,
	leaders cardCompareLeaders,
	width int,
	secret string,
) []styledLine {
	key := "card:" + card.CardID
	selected := card.CardID == d.SelectedCardID
	prefix := "  "
	if selected {
		prefix = "> "
	}
	title := cardDisplayName(card.CardID, d.CardTitles, secret)
	stage := cardStageRU(card.State)
	var badges []string
	if card.DeveloperEffort.OpenTurns > 0 {
		badges = append(badges, "[идёт]")
	}
	if leaders.TimeLeaderIDs[card.CardID] {
		if leaders.TimeCoveragePartial {
			badges = append(badges, "[макс. время*]")
		} else {
			badges = append(badges, "[макс. время]")
		}
	}
	if leaders.TokenLeaderIDs[card.CardID] {
		if leaders.TokenCoveragePartial {
			badges = append(badges, "[макс. токены*]")
		} else {
			badges = append(badges, "[макс. токены]")
		}
	}
	head := fmt.Sprintf("%d. [%s] %s", idx+1, stage, title)
	if len(badges) > 0 {
		head += " " + strings.Join(badges, " ")
	}
	headStyle := ""
	switch card.State {
	case "done":
		headStyle = ansiDim
	case "development", "review":
		headStyle = ansiGreen
	}
	if selected {
		headStyle = ansiReverse
	}
	lines = appendIndentedWrappedKeyed(lines, prefix, head, width, headStyle, secret, key)

	depLabel := "Ожид. завис."
	if len(card.DependsOn) > 0 {
		depLabel = fmt.Sprintf("Ожид. завис. (%d)", len(card.DependsOn))
	}
	depStr := formatCardStageTimeMetric(card.DependencyWaitInPeriod, true)
	queueStr := formatCardStageTimeMetric(card.QueueTimeInPeriod, true)
	devStr := formatCardDevEffort(card.DeveloperEffort)
	revMetric, hasRev := card.StageTime["review"]
	revStr := formatCardStageTimeMetric(revMetric, hasRev)
	timingLine := fmt.Sprintf("%s: %s · Очередь: %s · Акт. разраб.: %s · Ревью карточки: %s",
		depLabel, depStr, queueStr, devStr, revStr)
	lines = appendIndentedWrappedKeyed(lines, "    ", timingLine, width, "", secret, key)

	retLine := fmt.Sprintf("Возвраты: всего %d (с ревью %d) · Токены разраб.: %s",
		card.Quality.ReworkReturns, card.Quality.ReviewReturns, formatCardDevTokens(card.Usage.TotalTokens))
	lines = appendIndentedWrappedKeyed(lines, "    ", retLine, width, ansiDim, secret, key)
	return lines
}

func sliceCardCompareLines(lines []styledLine, cur *ViewFrame, bodyHeight int) []styledLine {
	cc := cur.CardCompare
	if cc != nil {
		cc.hasSelBounds = false
		cc.lastBodyHeight = bodyHeight
	}
	if cc != nil && cc.SelectedCardID != "" {
		selKey := "card:" + cc.SelectedCardID
		selFirst := -1
		selLast := -1
		for i, l := range lines {
			if l.key == selKey {
				if selFirst == -1 {
					selFirst = i
				}
				selLast = i
			}
		}
		if selFirst >= 0 {
			cc.selFirstLine = selFirst
			cc.selLastLine = selLast
			cc.hasSelBounds = true
			if cc.ensureSelectedVisible {
				cur.scrollToEnd = false
				if selFirst < cur.Scroll {
					cur.Scroll = selFirst
				} else if selLast >= cur.Scroll+bodyHeight {
					if selLast-selFirst+1 >= bodyHeight {
						cur.Scroll = selFirst
					} else {
						cur.Scroll = selLast - bodyHeight + 1
					}
				}
			}
		}
		cc.ensureSelectedVisible = false
	}
	return sliceScrolledLines(lines, cur, bodyHeight)
}
