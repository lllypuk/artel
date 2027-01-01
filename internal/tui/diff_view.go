package tui

import (
	"context"
	"fmt"
	"strings"

	"github.com/lllypuk/artel/internal/domain"
)

// RequestDiffDetail holds read-only unified patch state for ViewRequestDiff
// (either request-scoped local/chain diff or task_result_v1 per-card task/chain diff).
type RequestDiffDetail struct {
	RequestID   string
	CardID      string
	CardTitle   string
	ShortID     int64
	ProjectName string
	Scope       string // "local"/"chain" (request) or "task"/"chain" (card)
	Loaded      bool
	LoadError   string
	Patch       *domain.RequestDiffPatch
}

// RequestDiffUpdate carries one completed request or card diff response.
type RequestDiffUpdate struct {
	RequestID string
	CardID    string
	Scope     string
	Patch     domain.RequestDiffPatch
	Err       error
}

// GetRequestDiff fetches a bounded, escape-safe unified patch via GET /v1/requests/{id}/diff.
func (c *Client) GetRequestDiff(ctx context.Context, requestID, scope string) (domain.RequestDiffPatch, error) {
	if !isCanonicalUUID(requestID) {
		return domain.RequestDiffPatch{}, fmt.Errorf("%w: invalid request id", ErrUnavailable)
	}
	if scope != "chain" {
		scope = "local"
	}
	var out domain.RequestDiffPatch
	if err := c.getJSON(ctx, "/v1/requests/"+requestID+"/diff?scope="+scope, &out); err != nil {
		return domain.RequestDiffPatch{}, err
	}
	return out, nil
}

// GetCardDiff fetches a bounded, escape-safe per-card unified patch via
// GET /v1/requests/{request}/cards/{card}/diff for task_result_v1 cards.
func (c *Client) GetCardDiff(ctx context.Context, requestID, cardID, scope string) (domain.RequestDiffPatch, error) {
	if !isCanonicalUUID(requestID) || !isCanonicalUUID(cardID) {
		return domain.RequestDiffPatch{}, fmt.Errorf("%w: invalid request or card id", ErrUnavailable)
	}
	if scope != "chain" {
		scope = "task"
	}
	var out domain.RequestDiffPatch
	if err := c.getJSON(ctx, "/v1/requests/"+requestID+"/cards/"+cardID+"/diff?scope="+scope, &out); err != nil {
		return domain.RequestDiffPatch{}, err
	}
	return out, nil
}

func (s *State) openRequestDiff(requestID string, shortID int64, projectName string) Action {
	if requestID == "" {
		return Action{Kind: ActionNone}
	}
	d := &RequestDiffDetail{
		RequestID:   requestID,
		ShortID:     shortID,
		ProjectName: projectName,
		Scope:       "local",
	}
	s.Views = append(s.Views, ViewFrame{
		Kind:        ViewRequestDiff,
		RequestDiff: d,
	})
	return Action{
		Kind:      ActionFetchDetail,
		View:      ViewRequestDiff,
		RequestID: requestID,
		DiffScope: d.Scope,
	}
}

func (s *State) openCardDiff(requestID, cardID string, shortID int64, cardTitle, projectName string) Action {
	if requestID == "" || cardID == "" {
		return Action{Kind: ActionNone}
	}
	d := &RequestDiffDetail{
		RequestID:   requestID,
		CardID:      cardID,
		CardTitle:   cardTitle,
		ShortID:     shortID,
		ProjectName: projectName,
		Scope:       "task",
	}
	s.Views = append(s.Views, ViewFrame{
		Kind:        ViewRequestDiff,
		RequestDiff: d,
	})
	return Action{
		Kind:      ActionFetchDetail,
		View:      ViewRequestDiff,
		RequestID: requestID,
		CardID:    cardID,
		DiffScope: d.Scope,
	}
}

// ApplyRequestDiff updates matching open ViewRequestDiff frames, ignoring late
// responses from another request, card, or scope.
func (s *State) ApplyRequestDiff(upd RequestDiffUpdate) {
	for i := range s.Views {
		frame := &s.Views[i]
		if frame.Kind != ViewRequestDiff || frame.RequestDiff == nil {
			continue
		}
		d := frame.RequestDiff
		if d.RequestID != upd.RequestID || d.CardID != upd.CardID || d.Scope != upd.Scope {
			continue
		}
		if upd.Err != nil {
			d.LoadError = formatLoadErrorRU(upd.Err)
			d.Loaded = false
			continue
		}
		cp := upd.Patch
		d.Patch = &cp
		d.Loaded = true
		d.LoadError = ""
	}
}

func (s *State) handleRequestDiffKey(k Key, pageHeight int) Action {
	cur := s.CurrentView()
	if isBackKey(k) {
		s.popView()
		return s.refreshActionForCurrentView()
	}
	if applyDetailScrollKey(cur, k, pageHeight) {
		return Action{Kind: ActionNone}
	}
	if matchRune(k, "cCсС") && cur.RequestDiff != nil {
		d := cur.RequestDiff
		defaultScope := "local"
		if d.CardID != "" {
			defaultScope = "task"
		}
		if d.Scope == "chain" {
			d.Scope = defaultScope
		} else {
			d.Scope = "chain"
		}
		d.Loaded = false
		d.LoadError = ""
		cur.Scroll = 0
		cur.scrollToEnd = false
		return Action{
			Kind:      ActionFetchDetail,
			View:      ViewRequestDiff,
			RequestID: d.RequestID,
			CardID:    d.CardID,
			DiffScope: d.Scope,
		}
	}
	return Action{Kind: ActionNone}
}

func (r *runner) launchRequestDiffFetch(detCtx context.Context, seq uint64, next pendingDetailAction) {
	reqID := next.action.RequestID
	cardID := next.action.CardID
	scope := next.action.DiffScope
	if cardID != "" {
		if scope != "chain" {
			scope = "task"
		}
		go func() {
			patch, err := r.client.GetCardDiff(detCtx, reqID, cardID, scope)
			upd := &RequestDiffUpdate{
				RequestID: reqID,
				CardID:    cardID,
				Scope:     scope,
				Patch:     patch,
				Err:       err,
			}
			select {
			case r.detailCh <- detailResult{seq: seq, requestDiff: upd}:
			case <-detCtx.Done():
			}
		}()
		return
	}
	if scope != "chain" {
		scope = "local"
	}
	go func() {
		patch, err := r.client.GetRequestDiff(detCtx, reqID, scope)
		upd := &RequestDiffUpdate{
			RequestID: reqID,
			Scope:     scope,
			Patch:     patch,
			Err:       err,
		}
		select {
		case r.detailCh <- detailResult{seq: seq, requestDiff: upd}:
		case <-detCtx.Done():
		}
	}()
}

func formatRequestDiffHeader(d *RequestDiffDetail) string {
	if d.CardID != "" {
		cardLabel := ShortID(d.CardID)
		if d.ShortID > 0 {
			cardLabel = fmt.Sprintf("#%d (%s)", d.ShortID, cardLabel)
		}
		scopeLabel := "diff карточки"
		if d.Scope == "chain" {
			scopeLabel = "diff цепочки зависимостей"
		}
		if d.CardTitle != "" {
			return fmt.Sprintf(" DIFF КАРТОЧКИ %s %s · %s · Проект: %s", cardLabel, SanitizeInline(d.CardTitle), scopeLabel, SanitizeInline(d.ProjectName))
		}
		return fmt.Sprintf(" DIFF КАРТОЧКИ %s · %s · Проект: %s", cardLabel, scopeLabel, SanitizeInline(d.ProjectName))
	}
	reqLabel := ShortID(d.RequestID)
	if d.ShortID > 0 {
		reqLabel = fmt.Sprintf("#%d (%s)", d.ShortID, reqLabel)
	}
	scopeLabel := "локальный diff"
	if d.Scope == "chain" {
		scopeLabel = "diff всей цепочки follow-up"
	}
	if d.Patch != nil && d.Patch.CardID != "" {
		return fmt.Sprintf(" DIFF ЗАДАЧИ %s (карточка %s) · %s · Проект: %s", reqLabel, ShortID(d.Patch.CardID), scopeLabel, SanitizeInline(d.ProjectName))
	}
	return fmt.Sprintf(" DIFF ЗАДАЧИ %s · %s · Проект: %s", reqLabel, scopeLabel, SanitizeInline(d.ProjectName))
}

func diffUnavailableReasonRU(reason string) string {
	switch reason {
	case "task_result_select_card":
		return "в task_result_v1 выберите конкретную карточку"
	case "artifact_deliverable":
		return "артефактная карточка без Git-diff"
	case "no_result_revision":
		return "у запроса нет итоговой ревизии"
	case "revisions_unavailable":
		return "ревизии для сравнения пока недоступны"
	case "invalid_repository":
		return "репозиторий недоступен"
	case "workspace_not_ready":
		return "рабочая копия ещё не готова"
	case "workspace_invalid":
		return "рабочая копия не прошла проверку"
	case "binding_changed":
		return "привязка рабочей копии изменилась"
	default:
		if reason == "" {
			return "причина не указана"
		}
		return SanitizeInline(reason)
	}
}

func renderRequestDiffBody(s *State, cur *ViewFrame, width, bodyHeight int) []styledLine {
	d := cur.RequestDiff
	if d == nil {
		return []styledLine{{text: "  Нет данных diff.", style: ansiDim}}
	}
	lines := []styledLine{
		{text: formatRequestDiffHeader(d), style: ansiBoldCyn},
	}
	if d.LoadError != "" {
		lines = append(lines, styledLine{}, styledLine{text: "  Ошибка загрузки diff: " + d.LoadError, style: ansiBoldRed})
		return sliceScrolledLines(lines, cur, bodyHeight)
	}
	if !d.Loaded || d.Patch == nil {
		lines = append(lines, styledLine{}, styledLine{text: "  Загрузка diff из arteld…", style: ansiYellow})
		return sliceScrolledLines(lines, cur, bodyHeight)
	}
	p := d.Patch
	if !p.Available {
		lines = append(lines, styledLine{}, styledLine{
			text:  "  Патч недоступен: " + diffUnavailableReasonRU(p.UnavailableReason),
			style: ansiYellow,
		})
		if p.Note != "" {
			for _, wl := range WrapText(SanitizeInline(RedactSecret(p.Note, s.Secret)), max(16, width-2)) {
				lines = append(lines, styledLine{text: "  " + wl, style: ansiCyan})
			}
		}
		return sliceScrolledLines(lines, cur, bodyHeight)
	}
	lines = append(lines, styledLine{
		text:  fmt.Sprintf(" Диапазон: %s · файлов: %d", SanitizeInline(p.Range), p.ChangedFiles),
		style: ansiDim,
	})
	if p.Note != "" {
		lines = append(lines, styledLine{text: " " + SanitizeInline(p.Note), style: ansiCyan})
	}
	if p.HiddenCount > 0 {
		lines = append(lines, styledLine{text: fmt.Sprintf(" ! Скрыто чувствительных путей: %d", p.HiddenCount), style: ansiYellow})
	}
	if p.Truncated {
		lines = append(lines, styledLine{text: " ! Патч усечён по лимиту размера (truncated=true).", style: ansiYellow})
	}
	lines = append(lines, styledLine{text: strings.Repeat("─", width), style: ansiDim})
	if p.Patch == "" {
		lines = append(lines, styledLine{text: "  (изменений нет или все пути скрыты)", style: ansiDim})
		return sliceScrolledLines(lines, cur, bodyHeight)
	}
	wrapW := max(16, width-1)
	for _, rawLine := range strings.Split(p.Patch, "\n") {
		style := ""
		switch {
		case strings.HasPrefix(rawLine, "+++") || strings.HasPrefix(rawLine, "---") || strings.HasPrefix(rawLine, "diff --git"):
			style = ansiBold
		case strings.HasPrefix(rawLine, "@@"):
			style = ansiCyan
		case strings.HasPrefix(rawLine, "+"):
			style = ansiGreen
		case strings.HasPrefix(rawLine, "-"):
			style = ansiRed
		}
		clean := SanitizePreservingSpaces(RedactSecret(rawLine, s.Secret))
		for _, seg := range wrapDiffPatchLine(clean, wrapW) {
			lines = append(lines, styledLine{text: " " + seg, style: style})
		}
	}
	return sliceScrolledLines(lines, cur, bodyHeight)
}

func wrapDiffPatchLine(s string, maxWidth int) []string {
	if s == "" || DisplayWidth(s) <= maxWidth {
		return []string{s}
	}
	var out []string
	var cur strings.Builder
	curW := 0
	for _, r := range s {
		rw := DisplayWidth(string(r))
		if curW > 0 && curW+rw > maxWidth {
			out = append(out, cur.String())
			cur.Reset()
			curW = 0
		}
		cur.WriteRune(r)
		curW += rw
	}
	if cur.Len() > 0 {
		out = append(out, cur.String())
	}
	return out
}

func formatRequestDiffFooter(d *RequestDiffDetail, width int) string {
	toggle := "c цепочка"
	if d != nil && d.Scope == "chain" {
		if d.CardID != "" {
			toggle = "c карточка"
		} else {
			toggle = "c локальный"
		}
	}
	return Truncate(" ↑/↓ прокрутка · PgUp/Dn страница · "+toggle+" · Esc назад · r обновить · q выход", width)
}
