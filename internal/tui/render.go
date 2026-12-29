package tui

import (
	"fmt"
	"strings"
	"time"

	"github.com/lllypuk/artel/internal/domain"
)

const (
	ansiReset   = "\x1b[0m"
	ansiBold    = "\x1b[1m"
	ansiDim     = "\x1b[2m"
	ansiReverse = "\x1b[7m"
	ansiRed     = "\x1b[31m"
	ansiGreen   = "\x1b[32m"
	ansiYellow  = "\x1b[33m"
	ansiCyan    = "\x1b[36m"
	ansiBoldRed = "\x1b[1;31m"
	ansiBoldYel = "\x1b[1;33m"
	ansiBoldCyn = "\x1b[1;36m"
	ansiBoldGrn = "\x1b[1;32m"
)

type styledSpan struct {
	text  string
	style string
}

type styledLine struct {
	text  string
	style string
	spans []styledSpan
	key   string
}

// Render renders the complete screen frame with ANSI escape codes clipped strictly
// to width x height terminal cells, redacting any known secret before truncation.
func Render(s *State, width, height int, now time.Time) string {
	lines := buildScreenLines(s, width, height, now)
	var b strings.Builder
	b.Grow(len(lines) * (width + 16))
	b.WriteString("\x1b[H")
	for i, line := range lines {
		if len(line.spans) > 0 {
			renderStyledSpans(&b, line.spans, width, s.Secret)
		} else {
			safe := SanitizePreservingSpaces(RedactSecret(line.text, s.Secret))
			fitted := PadRight(safe, width)
			if line.style != "" {
				b.WriteString(line.style)
				b.WriteString(fitted)
				b.WriteString(ansiReset)
			} else {
				b.WriteString(fitted)
			}
		}
		if i < len(lines)-1 {
			b.WriteString("\r\n")
		}
	}
	return b.String()
}

func renderStyledSpans(b *strings.Builder, spans []styledSpan, width int, secret string) {
	rem := width
	for _, sp := range spans {
		if rem <= 0 {
			break
		}
		safe := SanitizePreservingSpaces(RedactSecret(sp.text, secret))
		clipped := Truncate(safe, rem)
		w := DisplayWidth(clipped)
		if w == 0 {
			continue
		}
		if sp.style != "" {
			b.WriteString(sp.style)
			b.WriteString(clipped)
			b.WriteString(ansiReset)
		} else {
			b.WriteString(clipped)
		}
		rem -= w
	}
	if rem > 0 {
		b.WriteString(strings.Repeat(" ", rem))
	}
}

// RenderPlainLines renders the screen without ANSI color sequences for
// deterministic assertions in tests.
func RenderPlainLines(s *State, width, height int, now time.Time) []string {
	lines := buildScreenLines(s, width, height, now)
	out := make([]string, len(lines))
	for i, line := range lines {
		if len(line.spans) > 0 {
			var sb strings.Builder
			for _, sp := range line.spans {
				sb.WriteString(SanitizePreservingSpaces(RedactSecret(sp.text, s.Secret)))
			}
			out[i] = strings.TrimRight(Truncate(sb.String(), width), " ")
			continue
		}
		safe := SanitizePreservingSpaces(RedactSecret(line.text, s.Secret))
		out[i] = strings.TrimRight(Truncate(safe, width), " ")
	}
	return out
}

func buildScreenLines(s *State, width, height int, now time.Time) []styledLine {
	if width < 20 {
		width = 20
	}
	if height < 1 {
		height = 1
	}
	header := renderHeader(s, width, now)
	footer := renderFooter(s, width)
	if height == 1 {
		return header[:1]
	}
	if height == 2 {
		return []styledLine{header[0], footer}
	}
	if len(header) > height-2 {
		header = header[:height-2]
	}
	bodyHeight := height - len(header) - 1
	if bodyHeight < 1 {
		bodyHeight = 1
	}

	body := renderViewBody(s, s.CurrentView(), width, bodyHeight, now)

	out := make([]styledLine, 0, height)
	out = append(out, header...)
	for len(body) < bodyHeight {
		body = append(body, styledLine{})
	}
	if len(body) > bodyHeight {
		body = body[:bodyHeight]
	}
	out = append(out, body...)
	out = append(out, footer)
	if len(out) > height {
		out = out[:height]
	}
	return out
}

func renderViewBody(s *State, cur *ViewFrame, width, bodyHeight int, now time.Time) []styledLine {
	switch cur.Kind {
	case ViewHelp:
		return renderHelpBody(s, cur, width, bodyHeight)
	case ViewKanbanTasks:
		return renderKanbanTasksBody(s, cur, width, bodyHeight, now)
	case ViewFlow:
		return renderFlowBody(s, cur, width, bodyHeight)
	case ViewMergeTrain:
		return renderMergeTrainBody(s, cur, width, bodyHeight)
	case ViewInbox:
		return renderInboxBody(s, cur, width, bodyHeight)
	case ViewConfirmWrite:
		return renderWriteModalBody(s, cur, width, bodyHeight)
	case ViewAttention:
		return renderAttentionDetailBody(s, cur, width, bodyHeight)
	case ViewRequest:
		return renderRequestDetailBody(s, cur, width, bodyHeight, now)
	case ViewRequestDiff:
		return renderRequestDiffBody(s, cur, width, bodyHeight)
	case ViewRequestReport:
		return renderRequestReportBody(s, cur, width, bodyHeight)
	case ViewCardCompare:
		return renderCardCompareBody(s, cur, width, bodyHeight)
	case ViewCardHistory:
		return renderCardHistoryBody(s, cur, width, bodyHeight)
	case ViewAgentCompare:
		return renderAgentCompareBody(s, cur, width, bodyHeight)
	case ViewRequestAcceptance:
		return renderRequestAcceptanceBody(s, cur, width, bodyHeight)
	default:
		return renderMainBody(s, width, bodyHeight)
	}
}

func renderHeader(s *State, width int, now time.Time) []styledLine {
	badge, badgeStyle := headerStatusBadge(s, now)
	badgeW := DisplayWidth(badge)
	title := "Artel — обзор всех проектов"
	if badgeW >= width {
		badge = Truncate(badge, width)
		title = ""
	} else {
		titleBudget := width - badgeW - 1
		if titleBudget <= 0 {
			title = ""
		} else {
			title = Truncate(title, titleBudget)
		}
	}
	var line1 string
	if title == "" {
		line1 = badge
	} else {
		gap := max(1, width-DisplayWidth(title)-DisplayWidth(badge))
		line1 = title + strings.Repeat(" ", gap) + badge
	}

	modeText := "только наблюдение"
	if s.WriteEnabled {
		modeText = "режим записи (--write)"
	}
	metaParts := make([]string, 0, 5)
	if ver := SanitizeInline(strings.TrimSpace(s.AppVersion)); ver != "" {
		metaParts = append(metaParts, ver)
	}
	metaParts = append(metaParts, modeText, "HTTP: "+SanitizeInline(s.Endpoint))
	if s.HasSnapshot {
		if s.Snapshot.IncompleteMetrics {
			metaParts = append(metaParts, "неполные метрики")
		}
		if s.Snapshot.HistoryTruncated {
			metaParts = append(metaParts, "показана часть истории")
		}
	}
	line2 := strings.Join(metaParts, " · ")

	lines := []styledLine{
		{text: line1, style: badgeStyle},
		{text: line2, style: ansiDim},
	}
	if s.Status == StatusDisconnected || s.Status == StatusAuthError {
		banner := s.LastError
		if s.HasSnapshot && !s.Snapshot.FetchedAt.IsZero() && s.Status == StatusDisconnected {
			banner += fmt.Sprintf(" (показаны прежние данные от %s)", s.Snapshot.FetchedAt.Format("15:04:05"))
		}
		lines = append(lines, styledLine{text: " ! " + banner, style: ansiBoldRed})
	} else if s.HasSnapshot && len(s.Snapshot.PartialWarnings) > 0 {
		warn := " ! Неполные данные: " + strings.Join(s.Snapshot.PartialWarnings, "; ")
		lines = append(lines, styledLine{text: warn, style: ansiBoldYel})
	}
	return lines
}

func headerStatusBadge(s *State, now time.Time) (string, string) {
	switch s.Status {
	case StatusLoading:
		return "[Загрузка…]", ansiBoldYel
	case StatusAuthError:
		return "[Ошибка доступа 401]", ansiBoldRed
	case StatusDisconnected:
		return "[Связь потеряна]", ansiBoldRed
	case StatusFresh:
		if !s.HasSnapshot {
			return "[Ожидание данных]", ansiBoldYel
		}
		totalReqs := len(s.Snapshot.ActiveRequests) + len(s.Snapshot.QueuedRequests) + len(s.Snapshot.DoneRequests)
		anyNonEmpty := false
		for _, p := range s.Snapshot.Projects {
			if !p.Empty {
				anyNonEmpty = true
				break
			}
		}
		ts := s.Snapshot.FetchedAt.Format("15:04:05")
		age := ""
		if !s.Snapshot.FetchedAt.IsZero() && now.After(s.Snapshot.FetchedAt) {
			sec := int(now.Sub(s.Snapshot.FetchedAt).Seconds())
			if sec >= 1 {
				age = fmt.Sprintf(" (%dс)", sec)
			}
		}
		if len(s.Snapshot.Projects) == 0 || (totalReqs == 0 && !anyNonEmpty) {
			return fmt.Sprintf("[Нет данных · %s%s]", ts, age), ansiBoldCyn
		}
		if s.Snapshot.IncompleteMetrics {
			return fmt.Sprintf("[Свежие · неполн. · %s%s]", ts, age), ansiBoldYel
		}
		return fmt.Sprintf("[Свежие · %s%s]", ts, age), ansiBoldGrn
	default:
		return "[Загрузка…]", ansiBoldYel
	}
}

func formatReportFooter(width int) string {
	candidates := []string{
		" ↑/↓ прокрутка · c/Enter сравнение карточек · a агенты · p приёмка и помощь · Esc назад · r обновить · ? справка · q выход",
		" ↑/↓ прокрутка · c/Enter сравнение карточек · a агенты · p приёмка и помощь · Esc назад · r · ? · q",
		" c/Enter карточки · a агенты · p приёмка · Esc назад · r · ? · q",
		" c/Enter карт. · a агенты · p приёмка · Esc · r · q",
		" c/Enter карт. · a агенты · p приёмка",
	}
	for _, c := range candidates {
		if DisplayWidth(c) <= width {
			return c
		}
	}
	return candidates[len(candidates)-1]
}

func renderFooter(s *State, width int) styledLine {
	cur := s.CurrentView()
	switch cur.Kind {
	case ViewHelp:
		return styledLine{text: " ↑/↓ прокрутка · Esc/Enter закрыть справку · q выход", style: ansiReverse}
	case ViewKanbanTasks:
		return styledLine{text: formatKanbanTasksFooter(cur.KanbanTasks, s.WriteEnabled, width), style: ansiReverse}
	case ViewFlow:
		return styledLine{text: formatFlowFooter(cur.Flow, width), style: ansiReverse}
	case ViewMergeTrain:
		return styledLine{text: formatMergeTrainFooter(cur.MergeTrain, width), style: ansiReverse}
	case ViewInbox:
		return styledLine{text: formatInboxFooter(s.WriteEnabled, width), style: ansiReverse}
	case ViewConfirmWrite:
		return styledLine{text: formatWriteModalFooter(cur.WriteModal, width), style: ansiReverse}
	case ViewAttention:
		return formatAttentionFooter(s, cur, width)
	case ViewRequest:
		return formatRequestFooter(s, cur, width)
	case ViewRequestDiff:
		return styledLine{text: formatRequestDiffFooter(cur.RequestDiff, width), style: ansiReverse}
	case ViewRequestReport:
		return styledLine{text: formatReportFooter(width), style: ansiReverse}
	case ViewCardCompare:
		return styledLine{text: " ↑/↓ выбор · Enter история карточки · Esc назад · r обновить · ? справка · q выход", style: ansiReverse}
	case ViewCardHistory:
		return styledLine{text: " ↑/↓ прокрутка · PgUp/Dn страница · Esc назад · r обновить · ? справка · q выход", style: ansiReverse}
	case ViewAgentCompare:
		return styledLine{text: " ↑/↓ прокрутка · PgUp/Dn страница · Esc назад · r обновить · ? справка · q выход", style: ansiReverse}
	case ViewRequestAcceptance:
		return styledLine{text: " ↑/↓ прокрутка · PgUp/Dn страница · Esc назад · r обновить · ? справка · q выход", style: ansiReverse}
	default:
		return styledLine{text: formatMainFooter(s.closedFilterLabel(), width), style: ansiReverse}
	}
}

func formatAttentionFooter(s *State, cur *ViewFrame, width int) styledLine {
	if s.canWriteAttention(cur.Attention) {
		return styledLine{text: Truncate(" ↑/↓ прокрутка · a ответить · Enter детали запроса · Esc назад · r обновить · q выход", width), style: ansiReverse}
	}
	return styledLine{text: " ↑/↓ прокрутка · Enter детали запроса · Esc назад · r обновить · q выход", style: ansiReverse}
}

func formatRequestFooter(s *State, cur *ViewFrame, width int) styledLine {
	extra := ""
	if cur.Request != nil {
		if _, ok := s.findAttentionForRequest(cur.Request.RequestID); ok {
			extra = " · o вопрос/блок"
		}
		if s.canWriteRequest(cur.Request) {
			extra += " · a ответить"
		}
	}
	return styledLine{text: Truncate(" ↑/↓ прокрутка · d diff · t/Enter время и ревью"+extra+" · Esc назад · r обновить · q выход", width), style: ansiReverse}
}

func renderMainBody(s *State, width, bodyHeight int) []styledLine {
	if s.Status == StatusLoading && !s.HasSnapshot {
		return []styledLine{
			{},
			{text: "  Загрузка состояния проектов и запросов с arteld…", style: ansiYellow},
			{text: "  Режим наблюдения: изменения выполняются через artelctl.", style: ansiDim},
		}
	}
	if !s.HasSnapshot {
		return []styledLine{
			{},
			{text: "  Нет данных от arteld. Ожидание автоматического восстановления связи…", style: ansiRed},
		}
	}

	pinned := renderPinnedAttention(s, width, bodyHeight)
	projStrip := renderProjectsStrip(s, width)
	sep := styledLine{text: strings.Repeat("─", width), style: ansiDim}

	topLines := make([]styledLine, 0, len(pinned)+len(projStrip)+1)
	topLines = append(topLines, pinned...)
	topLines = append(topLines, sep)
	topLines = append(topLines, projStrip...)

	feedHeight := bodyHeight - len(topLines)
	if feedHeight < 2 {
		if len(topLines) > bodyHeight-2 && bodyHeight >= 4 {
			topLines = topLines[:bodyHeight-2]
			feedHeight = 2
		} else {
			return topLines
		}
	}

	feedLines := renderFeedSection(s, width, feedHeight)
	out := make([]styledLine, 0, len(topLines)+len(feedLines))
	out = append(out, topLines...)
	out = append(out, feedLines...)
	return out
}

func formatAttentionHeader(s *State, width int) string {
	q := s.Snapshot.TotalQuestions
	b := s.Snapshot.TotalBlockers
	uncertain := s.Snapshot.AttentionUncertain
	candidates := []string{
		fmt.Sprintf(" ВНИМАНИЕ ПО ВСЕМ ПРОЕКТАМ — Вопросы владельцу: %d | Блокировки: %d", q, b),
		fmt.Sprintf(" ВНИМАНИЕ — Вопросы: %d | Блокировки: %d", q, b),
		fmt.Sprintf(" ВНИМАНИЕ: вопр %d | блок %d", q, b),
	}
	if uncertain {
		candidates = []string{
			fmt.Sprintf(" ВНИМАНИЕ ПО ВСЕМ ПРОЕКТАМ — Вопросы владельцу: %d | Блокировки: %d (неполн.)", q, b),
			fmt.Sprintf(" ВНИМАНИЕ — Вопросы: %d | Блокировки: %d (неполн.)", q, b),
			fmt.Sprintf(" ВНИМАНИЕ (неполн.): вопр %d | блок %d", q, b),
			fmt.Sprintf(" ВНИМАНИЕ: вопр %d? | блок %d?", q, b),
		}
	}
	for _, c := range candidates {
		if DisplayWidth(c) <= width {
			return c
		}
	}
	return candidates[len(candidates)-1]
}

func renderPinnedAttention(s *State, width, bodyHeight int) []styledLine {
	hdr := formatAttentionHeader(s, width)
	hdrStyle := ansiBoldCyn
	if s.Snapshot.TotalBlockers > 0 {
		hdrStyle = ansiBoldRed
	} else if s.Snapshot.TotalQuestions > 0 || s.Snapshot.AttentionUncertain {
		hdrStyle = ansiBoldYel
	}
	lines := []styledLine{{text: hdr, style: hdrStyle}}
	if len(s.Snapshot.Attention) == 0 {
		if s.Snapshot.AttentionUncertain {
			lines = append(lines, styledLine{
				text:  "  Неполные данные внимания — часть данных недоступна или усечена (состояние неполное).",
				style: ansiYellow,
			})
		} else {
			lines = append(lines, styledLine{text: "  Вопросов владельцу и блокировок нет.", style: ansiDim})
		}
		return lines
	}

	maxItems := min(5, max(1, bodyHeight/3))
	selectedIdx := -1
	for i, item := range s.Snapshot.Attention {
		if item.Key == s.SelectedKey {
			selectedIdx = i
			break
		}
	}
	start := 0
	if selectedIdx >= maxItems {
		start = selectedIdx - maxItems + 1
	}
	end := min(len(s.Snapshot.Attention), start+maxItems)

	for i := start; i < end; i++ {
		item := s.Snapshot.Attention[i]
		selected := item.Key == s.SelectedKey
		lines = append(lines, formatAttentionLine(item, selected, width))
	}
	if end < len(s.Snapshot.Attention) || start > 0 {
		lines = append(lines, styledLine{
			text:  fmt.Sprintf("  … показаны %d–%d из %d (используйте ↑/↓ или Tab)", start+1, end, len(s.Snapshot.Attention)),
			style: ansiDim,
		})
	}
	return lines
}

func formatAttentionLine(item AttentionItem, selected bool, width int) styledLine {
	prefix := "  "
	if selected {
		prefix = "> "
	}
	tag := "[Вопрос]"
	style := ansiYellow
	summary := item.QuestionPreview
	if summary == "" {
		summary = item.RequestGoal
	}
	if item.Kind == AttentionBlocker {
		tag = "[Блокировка]"
		style = ansiRed
		target := item.Role
		if item.CardTitle != "" {
			target = item.CardTitle
		}
		summary = fmt.Sprintf("%s: %s", target, item.BlockerKind)
	}
	dur := FormatDurationMS(item.ElapsedMS)
	right := " · " + dur
	leftBase := fmt.Sprintf("%s%s [%s] ", prefix, tag, item.ProjectName)
	avail := width - DisplayWidth(leftBase) - DisplayWidth(right)
	if avail < 10 {
		avail = 10
	}
	text := leftBase + Truncate(summary, avail) + right
	if selected {
		style = ansiReverse
	}
	return styledLine{text: text, style: style, key: item.Key}
}

func renderProjectsStrip(s *State, width int) []styledLine {
	if len(s.Snapshot.Projects) == 0 {
		return []styledLine{{text: " Проекты (0): активных проектов нет (добавьте через artelctl projects register)", style: ansiDim}}
	}
	parts := make([]string, 0, len(s.Snapshot.Projects))
	emptyCount := 0
	for _, p := range s.Snapshot.Projects {
		entry, isEmpty := formatProjectStripEntry(p, s.Snapshot.DoneTruncated)
		if isEmpty {
			emptyCount++
		}
		parts = append(parts, entry)
	}
	head := fmt.Sprintf(" Проекты (%d", len(s.Snapshot.Projects))
	if emptyCount > 0 {
		head += fmt.Sprintf(", пустых: %d", emptyCount)
	}
	head += "): "
	full := head + strings.Join(parts, " · ")
	wrapped := WrapText(full, width)
	if len(wrapped) > 2 {
		wrapped = []string{wrapped[0], Truncate(wrapped[1], width-1) + "…"}
	}
	out := make([]styledLine, len(wrapped))
	for i, w := range wrapped {
		out[i] = styledLine{text: w, style: ansiCyan}
	}
	return out
}

func formatProjectStripEntry(p ProjectOverview, doneTruncated bool) (string, bool) {
	if p.Empty {
		return fmt.Sprintf("%s (пуст)", p.Name), true
	}
	var flags []string
	if p.ActiveCount > 0 {
		flags = append(flags, fmt.Sprintf("акт:%d", p.ActiveCount))
	}
	if p.QueuedCount > 0 {
		if p.OpenCount > p.ActiveCount+p.QueuedCount {
			flags = append(flags, fmt.Sprintf("оч:%d+", p.QueuedCount))
		} else {
			flags = append(flags, fmt.Sprintf("оч:%d", p.QueuedCount))
		}
	} else if p.OpenCount > p.ActiveCount {
		flags = append(flags, fmt.Sprintf("откр:%d", p.OpenCount))
	}
	if p.QuestionCount > 0 {
		flags = append(flags, fmt.Sprintf("вопр:%d", p.QuestionCount))
	}
	if p.BlockerCount > 0 {
		flags = append(flags, fmt.Sprintf("блок:%d", p.BlockerCount))
	}
	if len(flags) == 0 {
		switch {
		case p.DoneCount > 0 && doneTruncated:
			flags = append(flags, fmt.Sprintf("заверш:%d+", p.DoneCount))
		case p.DoneCount > 0:
			flags = append(flags, fmt.Sprintf("заверш:%d", p.DoneCount))
		default:
			flags = append(flags, "есть заверш.")
		}
	}
	return fmt.Sprintf("%s (%s)", p.Name, strings.Join(flags, ", ")), false
}

func renderFeedSection(s *State, width, feedHeight int) []styledLine {
	var all []styledLine
	visibleDoneCount := 0
	if s.overviewClosedModeMatches() {
		visibleDoneCount = len(s.Snapshot.DoneRequests)
	}
	totalReqs := len(s.Snapshot.ActiveRequests) + len(s.Snapshot.QueuedRequests) + visibleDoneCount
	if totalReqs == 0 && s.overviewClosedModeMatches() {
		all = append(all, styledLine{text: " ЛЕНТА ЗАПРОСОВ", style: ansiBold})
		if !s.ShowAllClosed {
			all = append(all, styledLine{text: "  Активных и недавних задач (7д) нет. Нажмите z чтобы показать всю историю, или создайте запрос.", style: ansiDim})
		} else {
			all = append(all, styledLine{text: "  Запросов нет. Создайте запрос через artel run или artelctl requests create.", style: ansiDim})
		}
		return all
	}

	all = append(all, styledLine{
		text:  fmt.Sprintf(" АКТИВНЫЕ (%d)", len(s.Snapshot.ActiveRequests)),
		style: ansiBoldGrn,
	})
	if len(s.Snapshot.ActiveRequests) == 0 {
		all = append(all, styledLine{text: "  Нет активных запросов.", style: ansiDim})
	} else {
		for _, r := range s.Snapshot.ActiveRequests {
			all = append(all, formatActiveRequestLines(r, r.Key == s.SelectedKey, width)...)
		}
	}

	queueHeader := fmt.Sprintf(" ОЧЕРЕДЬ (%d)", len(s.Snapshot.QueuedRequests))
	if s.Snapshot.QueuedTruncated {
		if len(s.Snapshot.QueuedRequests) > 0 {
			queueHeader = fmt.Sprintf(" ОЧЕРЕДЬ (%d+, показана часть)", len(s.Snapshot.QueuedRequests))
		} else {
			queueHeader = " ОЧЕРЕДЬ (усечена)"
		}
	}
	all = append(all, styledLine{
		text:  queueHeader,
		style: ansiBoldCyn,
	})
	if len(s.Snapshot.QueuedRequests) == 0 {
		if s.Snapshot.QueuedTruncated {
			all = append(all, styledLine{text: "  Очередь усечена ограничением выборки (есть невыведенные запросы).", style: ansiYellow})
		} else {
			all = append(all, styledLine{text: "  Очередь пуста.", style: ansiDim})
		}
	} else {
		for _, r := range s.Snapshot.QueuedRequests {
			all = append(all, formatCompactRequestLine(r, r.Key == s.SelectedKey, width))
		}
	}

	if !s.overviewClosedModeMatches() {
		all = append(all, styledLine{
			text:  fmt.Sprintf("  ЗАВЕРШЁННЫЕ (%s) — обновление данных… (z: 7д/все)", s.closedFilterLabel()),
			style: ansiYellow,
		})
	} else if len(s.Snapshot.DoneRequests) > 0 {
		marker := "▸"
		hint := "Enter/c — раскрыть"
		if s.DoneExpanded {
			marker = "▾"
			hint = "Enter/c — свернуть"
		}
		sel := s.SelectedKey == "toggle:done"
		prefix := " "
		style := ansiDim
		if sel {
			prefix = ">"
			style = ansiReverse
		}
		all = append(all, styledLine{
			text:  fmt.Sprintf("%s %s ЗАВЕРШЁННЫЕ (%d) · %s — %s · z: 7д/все", prefix, marker, len(s.Snapshot.DoneRequests), s.closedFilterLabel(), hint),
			style: style,
			key:   "toggle:done",
		})
		if s.DoneExpanded {
			for _, r := range s.Snapshot.DoneRequests {
				all = append(all, formatDoneRequestLine(r, r.Key == s.SelectedKey, width))
			}
		}
	}

	return clipToSelectedWindow(all, s.SelectedKey, feedHeight)
}

func formatActiveRequestLines(r RequestRow, selected bool, width int) []styledLine {
	prefix := "  "
	if selected {
		prefix = "> "
	}
	stateBadge := "[" + r.DisplayState + "]"
	right := " " + stateBadge
	leftHead := fmt.Sprintf("%s[%s] ", prefix, r.ProjectName)
	avail := width - DisplayWidth(leftHead) - DisplayWidth(right)
	if avail < 10 {
		avail = 10
	}
	line1Text := leftHead + Truncate(r.Goal, avail) + right

	style1 := requestRowStyle(r)
	if selected {
		style1 = ansiReverse
	}

	timeText := FormatDurationMS(r.ElapsedMS)
	if r.DurationIncomplete {
		timeText += "*"
	}
	tokText := FormatTokens(r.TokensTotal, r.TokensKnown, r.TokensIncomplete, r.TokensOverflow)
	metricsTail := fmt.Sprintf(" · %s · ток:%s", timeText, tokText)
	leftBudget := width - 4 - DisplayWidth(metricsTail)
	var line2Text string
	if leftBudget >= 24 {
		rawTask := "Задача: " + r.CurrentTask
		rawAgent := "Агент: " + r.AgentLabel
		avail := leftBudget - 3 // separator " · "
		taskW := DisplayWidth(rawTask)
		agentW := DisplayWidth(rawAgent)
		if taskW+agentW <= avail {
			line2Text = "    " + rawTask + " · " + rawAgent + metricsTail
		} else {
			half := avail / 2
			taskBudget := min(taskW, half)
			agentBudget := avail - taskBudget
			if agentW < agentBudget {
				agentBudget = agentW
				taskBudget = avail - agentBudget
			}
			line2Text = "    " + Truncate(rawTask, max(8, taskBudget)) + " · " + Truncate(rawAgent, max(8, agentBudget)) + metricsTail
		}
	} else {
		line2Text = fmt.Sprintf("    %s · %s · %s", r.CurrentTask, timeText, tokText)
	}

	return []styledLine{
		{text: line1Text, style: style1, key: r.Key},
		{text: line2Text, style: ansiDim, key: r.Key},
	}
}

func formatCompactRequestLine(r RequestRow, selected bool, width int) styledLine {
	prefix := "  "
	if selected {
		prefix = "> "
	}
	right := fmt.Sprintf(" [%s · %s]", r.DisplayState, FormatDurationMS(r.ElapsedMS))
	left := fmt.Sprintf("%s[%s] ", prefix, r.ProjectName)
	avail := width - DisplayWidth(left) - DisplayWidth(right)
	if avail < 10 {
		avail = 10
	}
	style := ""
	if selected {
		style = ansiReverse
	}
	return styledLine{
		text:  left + Truncate(r.Goal, avail) + right,
		style: style,
		key:   r.Key,
	}
}

func formatDoneRequestLine(r RequestRow, selected bool, width int) styledLine {
	prefix := "  "
	if selected {
		prefix = "> "
	}
	summaryTag := "без итога"
	if r.HasSummary {
		summaryTag = "итог"
	}
	right := fmt.Sprintf(" [Завершён · %s]", summaryTag)
	if r.State == domain.RequestClosedExternal || r.State == domain.RequestPlanRejected {
		right = " [" + r.DisplayState + "]"
	}
	left := fmt.Sprintf("%s[%s] ", prefix, r.ProjectName)
	avail := width - DisplayWidth(left) - DisplayWidth(right)
	if avail < 10 {
		avail = 10
	}
	style := ansiDim
	if selected {
		style = ansiReverse
	}
	return styledLine{
		text:  left + Truncate(r.Goal, avail) + right,
		style: style,
		key:   r.Key,
	}
}

func requestRowStyle(r RequestRow) string {
	switch {
	case r.ActiveBlockers > 0:
		return ansiRed
	case r.OpenQuestions > 0:
		return ansiYellow
	case r.State == "in_progress":
		return ansiGreen
	default:
		return ""
	}
}

func clipToSelectedWindow(lines []styledLine, selectedKey string, height int) []styledLine {
	if len(lines) <= height {
		return lines
	}
	selFirst := -1
	selLast := -1
	for i, l := range lines {
		if l.key != "" && l.key == selectedKey {
			if selFirst == -1 {
				selFirst = i
			}
			selLast = i
		}
	}
	start := 0
	if selLast >= height {
		start = selLast - height + 1
	}
	if selFirst >= 0 && selFirst < start {
		start = selFirst
	}
	if start+height > len(lines) {
		start = max(0, len(lines)-height)
	}
	return lines[start : start+height]
}

func renderAttentionDetailBody(s *State, cur *ViewFrame, width, bodyHeight int) []styledLine {
	if cur.Attention == nil {
		return []styledLine{{text: "  Нет выбранного элемента внимания.", style: ansiDim}}
	}
	d := cur.Attention
	var lines []styledLine
	if d.Item.Kind == AttentionQuestion {
		lines = buildQuestionDetailLines(s, d, width)
	} else {
		lines = buildBlockerDetailLines(s, d, width)
	}
	return sliceScrolledLines(lines, cur, bodyHeight)
}

func buildQuestionDetailLines(s *State, d *AttentionDetail, width int) []styledLine {
	status := "Ожидает ответа владельца"
	statusStyle := ansiBoldYel
	switch {
	case d.Resolved:
		status = "Ответ записан"
		statusStyle = ansiBoldGrn
	case d.decisionCheckedAfterClosure:
		status = "Без ответа на момент закрытия запроса"
	case d.requestClosedExternal:
		status = "Запрос закрыт владельцем · ответ уточняется"
	case d.Stale:
		status = "Прежние данные (нет свежего ответа по проекту)"
		statusStyle = ansiBoldYel
	}
	contextLine := fmt.Sprintf(" Проект: %s · Запрос: %s · Автор: %s",
		d.Item.ProjectName, ShortID(d.Item.RequestID), d.Item.Author)
	if !d.requestClosedExternal {
		contextLine += " · Ожидание: " + FormatDurationMS(d.Item.ElapsedMS)
	}
	lines := []styledLine{
		{text: " ВОПРОС ВЛАДЕЛЬЦУ — " + status, style: statusStyle},
		{text: contextLine, style: ansiCyan},
	}
	if d.RefreshError != "" {
		lines = append(lines, styledLine{text: " ! Обновление не удалось: " + d.RefreshError + " (показаны прежние данные)", style: ansiYellow})
	}
	if d.Item.RequestGoal != "" {
		lines = appendWrappedSection(lines, "Цель запроса:", d.Item.RequestGoal, width, "", s.Secret)
	}
	if !d.Loaded {
		lines = append(lines, styledLine{}, styledLine{text: "  Загрузка полного текста вопроса…", style: ansiYellow})
		return lines
	}
	if d.ScanningHistory {
		lines = append(lines, styledLine{}, styledLine{text: "  Вопрос находится за пределами первого окна истории — чтение продолжается…", style: ansiYellow})
		return lines
	}
	if d.LoadError != "" {
		lines = append(lines, styledLine{}, styledLine{text: "  Ошибка: " + d.LoadError, style: ansiRed})
		return lines
	}
	if d.Decision == nil {
		return lines
	}
	return appendQuestionDecisionBody(lines, s, d, width)
}

func appendQuestionDecisionBody(lines []styledLine, s *State, d *AttentionDetail, width int) []styledLine {
	dec := d.Decision
	sec := s.Secret
	if dec.Scope != "" {
		lines = appendWrappedSection(lines, "Область решения:", dec.Scope, width, "", sec)
	}
	lines = appendWrappedSection(lines, "Вопрос:", dec.Question, width, ansiBold, sec)

	lines = append(lines, styledLine{}, styledLine{text: " Варианты:", style: ansiBoldCyn})
	canAnswer := !d.Resolved && !d.requestClosedExternal && dec.Choice == ""
	if !d.requestClosedExternal {
		quoteNote := "Отображение: внешние кавычки \"…\" и экранирование — только для различения на экране; для ввода в bash используйте строку «bash: --choice=...»."
		for _, wl := range WrapText(quoteNote, max(10, width-2)) {
			lines = append(lines, styledLine{text: "  " + wl, style: ansiDim})
		}
	}
	for i, opt := range dec.Options {
		prefix := fmt.Sprintf("  %d. ", i+1)
		display := FormatExactRepr(opt, sec)
		if opt == dec.Recommendation {
			display += " [рекомендовано]"
		}
		wrapped := WrapPreservingSpaces(display, max(10, width-DisplayWidth(prefix)))
		for j, wl := range wrapped {
			if j == 0 {
				lines = append(lines, styledLine{text: prefix + wl})
			} else {
				lines = append(lines, styledLine{text: "     " + wl})
			}
		}
		if canAnswer {
			bashLine := "bash: --choice=" + FormatBashArg(opt, sec)
			for _, wl := range WrapPreservingSpaces(bashLine, max(10, width-5)) {
				lines = append(lines, styledLine{text: "     " + wl, style: ansiDim})
			}
		}
	}
	if dec.Recommendation != "" {
		recText := FormatExactRepr(dec.Recommendation, sec)
		lines = appendExactSection(lines, "Рекомендация:", recText, width, ansiBoldGrn, sec)
	}
	if dec.Choice != "" {
		choiceText := FormatExactRepr(dec.Choice, sec)
		lines = appendExactSection(lines, "Записанный выбор владельца:", choiceText, width, ansiBoldGrn, sec)
	} else if canAnswer {
		lines = append(lines, styledLine{}, styledLine{text: " Ответ выполняется вне TUI через CLI (для оболочки bash; подставьте «--choice=...» выбранного варианта):", style: ansiDim})
		cmd := fmt.Sprintf("artelctl requests answer --request %s --decision %s --choice=<значение_из_строки_bash>", dec.RequestID, dec.ID)
		for _, wl := range WrapText(cmd, max(10, width-3)) {
			lines = append(lines, styledLine{text: "   " + wl, style: ansiDim})
		}
	}
	lines = append(lines, styledLine{}, styledLine{text: " Нажмите Enter чтобы перейти в детали связанного запроса, Esc — вернуться.", style: ansiCyan})
	return lines
}

func buildBlockerDetailLines(s *State, d *AttentionDetail, width int) []styledLine {
	status := "Активная блокировка"
	statusStyle := ansiBoldRed
	switch {
	case d.Resolved:
		status = "Блокировка снята"
		statusStyle = ansiBoldGrn
	case d.Stale:
		status = "Прежние данные (нет свежего ответа по проекту)"
		statusStyle = ansiBoldYel
	}
	lines := []styledLine{
		{text: " БЛОКИРОВКА — " + status, style: statusStyle},
		{text: fmt.Sprintf(" Проект: %s · Запрос: %s · Участник: %s · Длительность: %s",
			d.Item.ProjectName, ShortID(d.Item.RequestID), d.Item.Role, FormatDurationMS(d.Item.ElapsedMS)), style: ansiCyan},
	}
	if d.RefreshError != "" {
		lines = append(lines, styledLine{text: " ! Обновление не удалось: " + d.RefreshError + " (показаны прежние данные)", style: ansiYellow})
	}
	if d.Item.CardTitle != "" {
		lines = append(lines, styledLine{text: " Карточка: " + d.Item.CardTitle})
	}
	if d.Item.RequestGoal != "" {
		lines = appendWrappedSection(lines, "Цель запроса:", d.Item.RequestGoal, width, "", s.Secret)
	}
	lines = append(lines, styledLine{}, styledLine{text: " Причина блокировки: " + d.Item.BlockerKind, style: ansiBoldRed})
	lines = appendBlockerMetadataLines(lines, d, width, s.Secret)
	if !d.Loaded {
		return append(lines, styledLine{}, styledLine{text: "  Загрузка подробностей блокировки…", style: ansiYellow})
	}
	return appendBlockerBodyLines(lines, d, width, s.Secret)
}

func appendBlockerMetadataLines(lines []styledLine, d *AttentionDetail, width int, secret string) []styledLine {
	if d.Item.Blocker == nil {
		return lines
	}
	b := d.Item.Blocker
	var details []string
	appendField := func(name string, val *string) {
		if val != nil && *val != "" {
			details = append(details, name+"="+SanitizeInline(RedactSecret(*val, secret)))
		}
	}
	appendField("исход", b.Outcome)
	appendField("сбой", b.FailureKind)
	appendField("фаза", b.TurnPhase)
	appendField("остановка", b.StopReason)
	if len(details) > 0 {
		lines = appendWrappedSection(lines, "Диагностика:", strings.Join(details, " · "), width, "", secret)
	}
	agent := formatAgentSpec(d.Item.Role, b.Adapter, b.ConfiguredModel)
	if agent != "" && agent != "—" {
		lines = append(lines, styledLine{text: " Агент/модель: " + agent})
	}
	return lines
}

func appendBlockerBodyLines(lines []styledLine, d *AttentionDetail, width int, secret string) []styledLine {
	if d.LoadError != "" {
		lines = append(lines, styledLine{}, styledLine{text: "  Предупреждение: " + d.LoadError, style: ansiYellow})
	}
	if d.ChannelTruncated {
		lines = append(lines, styledLine{}, styledLine{
			text:  " Сообщение демона в канале: канал обрезан окном чтения — актуальная запись ещё дочитывается…",
			style: ansiYellow,
		})
	} else if d.ChannelNotice != "" {
		lines = appendWrappedSection(lines, "Сообщение демона в канале:", d.ChannelNotice, width, "", secret)
	}
	if d.LatestReview != nil {
		rv := d.LatestReview
		rvSummary := fmt.Sprintf("Раунд %d (%s): %s, блок. замечаний: %d",
			rv.Round, SanitizeInline(rv.Profile), reviewStateRU(rv.State), rv.GatingCount)
		if rv.StopReason != "" {
			rvSummary += " · " + SanitizeInline(RedactSecret(rv.StopReason, secret))
		}
		lines = appendWrappedSection(lines, "Последнее ревью:", rvSummary, width, "", secret)
	}
	if !d.Resolved {
		lines = append(lines, styledLine{}, styledLine{text: " Разбор и возобновление выполняются вне TUI через CLI:", style: ansiDim})
		cmd1 := fmt.Sprintf("artelctl requests channel --request %s", d.Item.RequestID)
		cmd2 := fmt.Sprintf("artelctl requests message --request %s --recipient %s --text \"<инструкция>\"", d.Item.RequestID, SanitizeInline(d.Item.Participant))
		for _, c := range []string{cmd1, cmd2} {
			for _, wl := range WrapText(c, max(10, width-3)) {
				lines = append(lines, styledLine{text: "   " + wl, style: ansiDim})
			}
		}
	}
	lines = append(lines, styledLine{}, styledLine{text: " Нажмите Enter чтобы перейти в детали связанного запроса, Esc — вернуться.", style: ansiCyan})
	return lines
}

func formatRequestDeliveryStageRU(stage string) string {
	switch stage {
	case domain.KanbanDeliveryStageDelivered:
		return "Поставлено (подтверждено в целевой ветке)"
	case domain.KanbanDeliveryStageVerified:
		return "Проверено независимо (локально, не опубликовано)"
	case domain.KanbanDeliveryStageLocal:
		return "Реализовано локально (без полного независимого подтверждения / не опубликовано)"
	default:
		return ""
	}
}

func renderRequestDetailBody(s *State, cur *ViewFrame, width, bodyHeight int, now time.Time) []styledLine {
	if cur.Request == nil {
		return []styledLine{{text: "  Нет выбранного запроса.", style: ansiDim}}
	}
	d := cur.Request
	reqTitle := ShortID(d.RequestID)
	if d.Request != nil && d.Request.ShortID > 0 {
		reqTitle = fmt.Sprintf("#%d (%s)", d.Request.ShortID, reqTitle)
	}
	lines := []styledLine{
		{text: fmt.Sprintf(" ДЕТАЛИ ЗАПРОСА %s — Проект: %s", reqTitle, d.ProjectName), style: ansiBoldCyn},
	}
	if stageText := formatRequestDeliveryStageRU(d.DeliveryStage); stageText != "" {
		lines = append(lines, styledLine{text: " Статус результата: " + stageText, style: ansiCyan})
	}
	if d.RefreshError != "" {
		lines = append(lines, styledLine{text: " ! " + d.RefreshError, style: ansiYellow})
	}
	if !d.Loaded {
		lines = append(lines, styledLine{}, styledLine{text: "  Загрузка данных запроса…", style: ansiYellow})
		return sliceScrolledLines(lines, cur, bodyHeight)
	}
	if d.LoadError != "" {
		lines = append(lines, styledLine{}, styledLine{text: "  Ошибка: " + d.LoadError, style: ansiRed})
		lines = appendRequestLiveUncertain(lines, s, width)
		return sliceScrolledLines(lines, cur, bodyHeight)
	}
	if d.Request != nil {
		req := d.Request
		revReq := "нет"
		if req.ReviewRequired {
			revReq = "обязательно (revmux)"
		}
		state := req.State
		s.syncRequestStateFromSnapshot(d.RequestID, &state)
		lines = append(lines, styledLine{
			text: fmt.Sprintf(" Состояние: %s · Внешнее ревью: %s · ID: %s", requestStateRU(state), revReq, req.ID),
		})
		lines = appendRequestRuntimeMetadataLines(lines, req, d.Cards, width, s.Secret)
		lines = appendRequestAcceptanceLines(lines, req, s.Secret)
		lines = appendWrappedSection(lines, "Цель:", req.Goal, width, ansiBold, s.Secret)
	}

	lines = appendRequestMetricsLines(lines, d, width, s.Secret)
	lines = appendRequestLiveLines(lines, s, d, width, now)
	lines = appendRequestFilesLines(lines, s, d, width, now)
	if d.Request != nil && d.Request.State == domain.RequestClosedExternal {
		for _, dec := range d.Decisions {
			if strings.TrimSpace(dec.Choice) == "" {
				lines = appendWrappedSection(lines, "Вопрос без ответа на момент закрытия:", dec.Question, width, ansiDim, s.Secret)
			}
		}
	}
	lines = appendRequestCardsLines(lines, d, width, s.Secret)
	lines = appendRequestSummaryLines(lines, d, width, s.Secret)
	if d.HistoryClipped {
		lines = append(lines, styledLine{}, styledLine{text: "  Примечание: часть длинной истории ограничена окном чтения.", style: ansiDim})
	}
	return sliceScrolledLines(lines, cur, bodyHeight)
}

func appendRequestMetricsLines(lines []styledLine, d *RequestDetail, width int, secret string) []styledLine {
	if d.Metrics == nil {
		return append(lines, styledLine{}, styledLine{text: " Метрики: н/д (неполные данные)", style: ansiYellow})
	}
	if d.finalMetricsPending() {
		lines = append(lines, styledLine{text: " Итоговые метрики ещё не подтверждены. Обновить вручную — r.", style: ansiYellow})
	}
	m := d.Metrics
	elapsed := m.Flow.OpenElapsedMS
	if m.Flow.State == "done" || elapsed == nil {
		elapsed = m.Flow.LeadTimeMS
	}
	tok := m.Usage.TotalTokens
	tokStr := FormatTokens(tok.Total, tok.Total != nil, tok.MissingTurns > 0, tok.Overflow)
	activeStr := formatEffortWallClock(m.Effort.Total)
	if m.Effort.Total.TotalMS != nil && m.Effort.Total.WallClockActiveMS != nil && *m.Effort.Total.TotalMS > *m.Effort.Total.WallClockActiveMS {
		activeStr += fmt.Sprintf(" (сумма ходов %s)", FormatReportDurationMS(m.Effort.Total.TotalMS))
	}
	summary := fmt.Sprintf("Время: %s · Активно ACP: %s · Ходы ACP: %d · Токены: %s",
		FormatReportDurationMS(elapsed), activeStr, m.Usage.ACPTurns, tokStr)
	lines = appendWrappedSection(lines, "Метрики:", summary, width, "", secret)
	lines = append(lines, styledLine{text: "  Отчёт «Время и ревью»: нажмите t или Enter", style: ansiCyan})
	if len(d.Reviews) > 0 {
		rv := d.Reviews[len(d.Reviews)-1]
		if rv.State != domain.RequestReviewPending && rv.State != domain.RequestReviewRunning {
			rvText := fmt.Sprintf("Раунд %d (%s): %s", rv.Round, SanitizeInline(rv.Profile), reviewStateRU(rv.State))
			lines = appendWrappedSection(lines, "Последнее записанное ревью:", rvText, width, ansiCyan, secret)
		}
	}
	return lines
}

func appendRequestCardsLines(lines []styledLine, d *RequestDetail, width int, secret string) []styledLine {
	if d.CardsFailed && len(d.Cards) == 0 {
		lines = append(lines, styledLine{}, styledLine{text: " Карточки: недоступны (ошибка загрузки)", style: ansiYellow})
		return lines
	}
	lines = append(lines, styledLine{}, styledLine{
		text:  fmt.Sprintf(" Карточки (%d):", len(d.Cards)),
		style: ansiBoldCyn,
	})
	if len(d.Cards) == 0 {
		return append(lines, styledLine{text: "  Карточек пока нет.", style: ansiDim})
	}
	for _, card := range d.Cards {
		stage := cardStageRU(card.State)
		extra := ""
		if len(card.DependsOn) > 0 {
			extra += fmt.Sprintf(" · завис:%d", len(card.DependsOn))
		}
		if card.Revision != "" {
			extra += " · " + ShortID(card.Revision)
		}
		cardTitle := SanitizeInline(RedactSecret(card.Title, secret))
		if card.ShortID > 0 {
			cardTitle = fmt.Sprintf("#%d %s", card.ShortID, cardTitle)
		}
		row := fmt.Sprintf("  [%s] %s%s", stage, cardTitle, extra)
		style := ""
		switch card.State {
		case "done":
			style = ansiDim
		case "development", "review":
			style = ansiGreen
		}
		for _, wl := range WrapText(row, max(10, width)) {
			lines = append(lines, styledLine{text: wl, style: style})
		}
	}
	return lines
}

func appendRequestSummaryLines(lines []styledLine, d *RequestDetail, width int, secret string) []styledLine {
	if d.Request != nil && d.Request.ExternalClosure != nil {
		closure := d.Request.ExternalClosure
		lines = append(lines, styledLine{}, styledLine{text: " Закрыт владельцем · " + SanitizeInline(closure.ClosedAt), style: ansiBoldCyn})
		lines = appendWrappedSection(lines, "Причина закрытия:", closure.Reason, width, "", secret)
		return appendWrappedSection(lines, "Ревизия внешнего результата:", closure.Revision, width, "", secret)
	}
	lines = append(lines, styledLine{}, styledLine{text: " Краткий итог и результат:", style: ansiBoldCyn})
	if d.Request == nil || d.Request.Result == nil {
		return append(lines, styledLine{text: "  Краткий итог пока отсутствует (запрос не завершён).", style: ansiDim})
	}
	res := d.Request.Result
	if strings.TrimSpace(res.Summary) != "" {
		lines = appendWrappedSection(lines, "  Итог:", res.Summary, width, ansiBoldGrn, secret)
	} else {
		lines = append(lines, styledLine{text: "  Текст краткого итога не записан.", style: ansiDim})
	}
	if res.Revision != "" {
		lines = append(lines, styledLine{text: "  Проверенная ревизия: " + SanitizeInline(res.Revision)})
	}
	if res.Verification != "" {
		lines = appendWrappedSection(lines, "  Проверка:", res.Verification, width, "", secret)
	}
	if d.Request.Workspace != nil {
		ws := d.Request.Workspace
		lines = append(lines, styledLine{
			text:  fmt.Sprintf("  Локальная ветка: %s (%s) · только локальная поставка", SanitizeInline(ws.Branch), SanitizeInline(ws.State)),
			style: ansiDim,
		})
	}
	return lines
}

func appendWrappedSection(lines []styledLine, label, text string, width int, bodyStyle, secret string) []styledLine {
	lines = append(lines, styledLine{}, styledLine{text: " " + label, style: ansiBoldCyn})
	redacted := RedactSecret(text, secret)
	for _, wl := range WrapText(redacted, max(10, width-2)) {
		lines = append(lines, styledLine{text: "  " + wl, style: bodyStyle})
	}
	return lines
}

func appendExactSection(lines []styledLine, label, text string, width int, bodyStyle, secret string) []styledLine {
	lines = append(lines, styledLine{}, styledLine{text: " " + label, style: ansiBoldCyn})
	redacted := RedactSecret(text, secret)
	for _, wl := range WrapPreservingSpaces(redacted, max(10, width-2)) {
		lines = append(lines, styledLine{text: "  " + wl, style: bodyStyle})
	}
	return lines
}

func sliceScrolledLines(lines []styledLine, cur *ViewFrame, bodyHeight int) []styledLine {
	maxScroll := max(0, len(lines)-bodyHeight)
	if cur.scrollToEnd {
		cur.Scroll = maxScroll
		cur.scrollToEnd = false
	}
	if cur.Scroll > maxScroll {
		cur.Scroll = maxScroll
	}
	if cur.Scroll < 0 {
		cur.Scroll = 0
	}
	end := min(len(lines), cur.Scroll+bodyHeight)
	return lines[cur.Scroll:end]
}

func renderHelpBody(s *State, cur *ViewFrame, width, bodyHeight int) []styledLine {
	title := "СПРАВКА ПО УПРАВЛЕНИЮ (ARTELTUI — ТОЛЬКО НАБЛЮДЕНИЕ)"
	footerNote := "Важно: без флага --write arteltui только читает состояние по авторизованному HTTP (ноль POST-запросов)."
	if s != nil && s.WriteEnabled {
		title = "СПРАВКА ПО УПРАВЛЕНИЮ (ARTELTUI — РЕЖИМ ЗАПИСИ --write)"
		footerNote = "Внимание: активен явный режим записи (--write). Отправка требует отдельного подтверждения; при потере ответа состояние сверяется по квитанции."
	}
	entries := []string{
		title,
	}
	if s != nil {
		if ver := SanitizeInline(strings.TrimSpace(s.AppVersion)); ver != "" {
			entries = append(entries, "Версия Artel: "+ver)
		}
	}
	entries = append(entries,
		"",
		"На главном экране:",
		"  ↑ / ↓ или j / k    — выбор вопроса, блокировки или запроса",
		"  PgUp / PgDn        — прокрутка списка по страницам",
		"  Home/g и End/G     — в начало или конец списка",
		"  Tab                — переход между блоком внимания и лентой",
		"  Enter или Пробел   — открыть элемент или раскрыть завершённые",
		"  c                  — раскрыть или свернуть завершённые запросы",
		"  z / я              — переключить показ закрытых задач (за 7 дней / все)",
		"  b / t              — открыть канбан задач",
		"  i                  — открыть «Входящие» (вопросы, планы, блокировки)",
		"  f                  — открыть экран «Поток задач»",
		"  m                  — открыть экран «Очередь MR» (только наблюдение)",
		"",
		"В деталях, «Время и ревью», «Приёмка и помощь», агентах, сравнении и истории карточки:",
		"  ↑ / ↓, j / k       — прокрутка; в сравнении — прокрутка высокой записи и выбор карточки",
		"  PgUp / PgDn        — прокрутка по страницам / переход по карточкам",
		"  Home/g и End/G     — в начало или в самый конец экрана",
		"  Enter или d        — из вопроса/блокировки открыть детали запроса",
		"  t или Enter        — из деталей запроса открыть отчёт «Время и ревью»",
		"  p                  — из «Время и ревью» открыть экран «Приёмка и помощь»",
		"  a                  — из «Время и ревью» сравнение агентов; в режиме --write (из Входящих/вопроса/запроса/канбана) — ответить/решить с подтверждением",
		"  c или Enter        — из «Время и ревью» открыть сравнение карточек",
		"  Enter              — из сравнения карточек открыть историю выбранной карточки",
		"  o                  — из деталей запроса открыть его вопрос или блокировку",
		"  Esc или Backspace  — вернуться назад с сохранением выбора и прокрутки",
		"",
		"На доске канбана задач (стартовый экран):",
		"  v                  — переключить режим «Карточки» ↔ «Запросы → Карточки»",
		"  ← / → или h / l    — колонки (или свернуть/развернуть запрос в режиме дерева)",
		"  ↑ / ↓ или j / k    — выбор карточки/запроса (PgUp/Dn, Home/g, End/G)",
		"  Tab                — переход к следующей непустой колонке",
		"  Enter              — открыть детали запроса выбранной задачи",
		"  d / в              — открыть unified diff задачи (c — локальный/цепочка)",
		"  z / я              — переключить показ закрытых задач (за 7 дней / все)",
		"  w / s / a          — только с --write: follow-up (done) / сменить агента / ответить",
		"  f                  — переключить фильтр проекта",
		"  i                  — открыть «Входящие»",
		"  m                  — открыть экран «Очередь MR»",
		"  [ / p и ] / n      — предыдущая и следующая страница доски",
		"  Esc или Backspace  — перейти в общий обзор проектов (или вернуться назад)",
		"",
		"Глобально (вне окна подтверждения записи) и в справке:",
		"  r                  — принудительное обновление (в окне записи: сверка квитанции / повтор загрузки)",
		"  ?                  — открыть/закрыть справку (вне окна записи; в справке также Esc, Backspace, Enter, h)",
		"  q или Ctrl+C       — безопасный выход (в окне записи q/r/? перехватываются модалкой; Ctrl+C выходит вне незавершённой вставки)",
		"",
		footerNote,
		"Ответы на вопросы и управление выполняются через artelctl.",
	)
	var lines []styledLine
	for i, e := range entries {
		style := ""
		if i == 0 {
			style = ansiBoldCyn
		}
		for _, wl := range WrapText(e, max(10, width-2)) {
			lines = append(lines, styledLine{text: " " + wl, style: style})
		}
	}
	return sliceScrolledLines(lines, cur, bodyHeight)
}

func appendRequestRuntimeMetadataLines(lines []styledLine, req *domain.Request, cards []domain.RequestCard, width int, secret string) []styledLine {
	if req == nil {
		return lines
	}
	lines = appendRequestBaseRevisionLine(lines, req, secret)
	lines = appendRequestProfileOverridesLine(lines, req.ProfileOverrides, cards, width, secret)
	lines = appendRequestCandidateCommitLine(lines, req.ActiveCandidateCommit, width, secret)
	return lines
}

func appendRequestBaseRevisionLine(lines []styledLine, req *domain.Request, secret string) []styledLine {
	pinnedBase := strings.TrimSpace(req.PinnedBaseRevision)
	wsBase := ""
	if req.Workspace != nil {
		wsBase = strings.TrimSpace(req.Workspace.BaseRevision)
	}
	switch {
	case wsBase != "" && pinnedBase != "" && wsBase == pinnedBase:
		return append(lines, styledLine{
			text:  " База: " + ShortID(SanitizeInline(RedactSecret(wsBase, secret))) + " (закреплена при create)",
			style: ansiDim,
		})
	case wsBase != "" && pinnedBase != "":
		return append(lines, styledLine{
			text: fmt.Sprintf(" База worktree: %s · база при create: %s",
				ShortID(SanitizeInline(RedactSecret(wsBase, secret))),
				ShortID(SanitizeInline(RedactSecret(pinnedBase, secret)))),
			style: ansiDim,
		})
	case pinnedBase != "":
		return append(lines, styledLine{
			text:  " Закреплённая база (create): " + ShortID(SanitizeInline(RedactSecret(pinnedBase, secret))),
			style: ansiDim,
		})
	case wsBase != "":
		return append(lines, styledLine{
			text:  " База worktree: " + ShortID(SanitizeInline(RedactSecret(wsBase, secret))),
			style: ansiDim,
		})
	default:
		return lines
	}
}

func appendRequestProfileOverridesLine(lines []styledLine, overrides []domain.RequestProfileOverride, cards []domain.RequestCard, width int, secret string) []styledLine {
	if len(overrides) == 0 {
		return lines
	}
	cardTitles := make(map[string]string, len(cards))
	for _, c := range cards {
		cardTitles[c.ID] = c.Title
	}
	parts := make([]string, 0, len(overrides))
	for _, ov := range overrides {
		scope := profileOverrideScopeRU(ov, cardTitles, secret)
		prof := SanitizeInline(RedactSecret(ov.ProfileName, secret))
		if ov.ProfileVersion != "" {
			prof += " (v" + ShortID(SanitizeInline(RedactSecret(ov.ProfileVersion, secret)))
			if ov.AttemptNo > 0 {
				prof += fmt.Sprintf(", попытка %d", ov.AttemptNo)
			}
			prof += ")"
		} else if ov.AttemptNo > 0 {
			prof += fmt.Sprintf(" (попытка %d)", ov.AttemptNo)
		}
		parts = append(parts, scope+" → "+prof)
	}
	return appendWrappedSection(lines, "Профиль (override):", strings.Join(parts, "; "), width, ansiCyan, secret)
}

func appendRequestCandidateCommitLine(lines []styledLine, cc *domain.RequestCandidateCommitSummary, width int, secret string) []styledLine {
	if cc == nil {
		return lines
	}
	statusText, statusStyle := candidateCommitStatusRU(cc.Status)
	details := fmt.Sprintf("%s · карт.%s v%d · попытка %d",
		statusText,
		ShortID(SanitizeInline(RedactSecret(cc.CardID, secret))),
		cc.CardVersion,
		cc.AttemptNo,
	)
	if cc.TargetSHA != "" {
		details += " · SHA " + ShortID(SanitizeInline(RedactSecret(cc.TargetSHA, secret)))
	}
	if cc.Status == domain.CandidateCommitAborted && cc.UpdatedAt != "" {
		if ts, ok := parseRFC3339Time(cc.UpdatedAt); ok {
			details += " · " + ts.UTC().Format("2006-01-02 15:04:05 UTC")
		}
	}
	if cc.FailureReason != "" {
		details += " · " + SanitizeInline(RedactSecret(cc.FailureReason, secret))
	}
	return appendWrappedSection(lines, "Фиксация кандидата:", details, width, statusStyle, secret)
}

func profileOverrideScopeRU(ov domain.RequestProfileOverride, cardTitles map[string]string, secret string) string {
	switch ov.ScopeKind {
	case domain.ProfileOverrideScopeRole:
		switch ov.ScopeValue {
		case domain.ExecutorRoleDeveloper:
			return "разработчик"
		case domain.ExecutorRoleCoordinator:
			return "координатор"
		default:
			return SanitizeInline(RedactSecret(ov.ScopeValue, secret))
		}
	case domain.ProfileOverrideScopeParticipant:
		short := ShortID(SanitizeInline(RedactSecret(ov.ScopeValue, secret)))
		if title := strings.TrimSpace(cardTitles[ov.ScopeValue]); title != "" {
			return fmt.Sprintf("карт.%s (%s)", short, SanitizeInline(RedactSecret(title, secret)))
		}
		return "карт." + short
	default:
		return SanitizeInline(RedactSecret(ov.ScopeKind+":"+ov.ScopeValue, secret))
	}
}

func candidateCommitStatusRU(status domain.CandidateCommitStatus) (string, string) {
	switch status {
	case domain.CandidateCommitSubmitted:
		return "ожидает фиксации демоном", ansiYellow
	case domain.CandidateCommitPrepared:
		return "подготовлен к фиксации ветки", ansiCyan
	case domain.CandidateCommitAborted:
		return "последняя неудачная фиксация", ansiBoldRed
	default:
		return string(status), ansiDim
	}
}

func acceptanceStatusRU(status domain.RequestAcceptanceStatus) (string, string) {
	switch status {
	case domain.AcceptanceStatusAwaitingChecks:
		return "ждёт обязательные проверки", ansiYellow
	case domain.AcceptanceStatusChecksRunning:
		return "обязательные проверки выполняются", ansiCyan
	case domain.AcceptanceStatusChecksFailed:
		return "обязательные проверки не пройдены", ansiRed
	case domain.AcceptanceStatusChecksUnavailable:
		return "обязательные проверки недоступны / заблокированы", ansiRed
	case domain.AcceptanceStatusChecksWaived:
		return "проверки: исключение владельца (waiver)", ansiYellow
	case domain.AcceptanceStatusChecksPassed:
		return "обязательные проверки пройдены", ansiGreen
	default:
		return "", ""
	}
}

func appendRequestAcceptanceLines(lines []styledLine, req *domain.Request, secret string) []styledLine {
	if req == nil {
		return lines
	}
	if req.Continuation != nil {
		lines = append(lines, styledLine{
			text:  fmt.Sprintf(" Продолжение: от %s (база %s, глубина %d)", ShortID(req.Continuation.ParentRequestID), ShortID(req.Continuation.PinnedBaseRevision), req.Continuation.ChainDepth),
			style: ansiCyan,
		})
		if len(req.Continuation.CarriedUnmetChecks) > 0 {
			lines = append(lines, styledLine{
				text:  "   Незакрытые проверки родителя: " + SanitizeInline(strings.Join(req.Continuation.CarriedUnmetChecks, ", ")),
				style: ansiYellow,
			})
		}
	}
	if req.Progress != nil {
		p := req.Progress
		envStyle := ansiGreen
		if p.EnvironmentStatus == domain.EnvironmentUnavailable {
			envStyle = ansiRed
		}
		lines = append(lines, styledLine{
			text: fmt.Sprintf(" Статусы: карточки=%s (%d/%d) · проверки=%s · окружение=%s · результат=%s",
				p.CardsAcceptance, p.AcceptedCards, p.TotalCards, p.VerificationReadiness, p.EnvironmentStatus, p.ResultReadiness),
			style: envStyle,
		})
		for _, r := range p.EnvironmentUnavailableReasons {
			lines = append(lines, styledLine{
				text:  "   ! окружение недоступно: " + SanitizeInline(RedactSecret(r, secret)),
				style: ansiRed,
			})
		}
	}
	if req.Workspace != nil && req.Workspace.State == "cleaned" {
		lines = append(lines, styledLine{
			text:  fmt.Sprintf(" Worktree очищен (слит в %s), локальная ветка сохранена", SanitizeInline(req.Workspace.CleanedTargetBranch)),
			style: ansiDim,
		})
	}
	if req.AcceptanceCriteria == nil || len(req.AcceptanceCriteria.Checks) == 0 {
		return lines
	}
	label, style := acceptanceStatusRU(req.AcceptanceStatus)
	if label != "" {
		lines = append(lines, styledLine{
			text:  fmt.Sprintf(" Приёмка (v%d): %s", req.AcceptanceCriteria.Version, label),
			style: style,
		})
	}
	for _, oc := range req.AcceptanceChecks {
		line := fmt.Sprintf("   • [%s] %s: %s", oc.Kind, oc.CheckID, oc.Status)
		if oc.Summary != "" {
			line += " — " + SanitizeInline(RedactSecret(oc.Summary, secret))
		}
		ocStyle := ansiDim
		switch oc.Status {
		case string(domain.AcceptanceCheckPassed):
			ocStyle = ansiGreen
		case "waived":
			ocStyle = ansiYellow
		case string(domain.AcceptanceCheckFailed), string(domain.AcceptanceCheckUnavailable),
			string(domain.AcceptanceCheckTimedOut), string(domain.AcceptanceCheckError),
			string(domain.AcceptanceCheckInterrupted), "missing", "stale_revision":
			ocStyle = ansiRed
		}
		lines = append(lines, styledLine{text: line, style: ocStyle})
	}
	return lines
}
