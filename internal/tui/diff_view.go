package tui

import (
	"context"
	"fmt"
	"strings"

	"github.com/lllypuk/artel/internal/domain"
)

// RequestDiffDetail holds read-only unified patch state for ViewRequestDiff.
type RequestDiffDetail struct {
	RequestID   string
	ShortID     int64
	ProjectName string
	Scope       string // "local" or "chain"
	Loaded      bool
	LoadError   string
	Patch       *domain.RequestDiffPatch
}

// RequestDiffUpdate carries one completed GET /v1/requests/{id}/diff response.
type RequestDiffUpdate struct {
	RequestID string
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

// ApplyRequestDiff updates matching open ViewRequestDiff frames, ignoring late
// responses from another request or scope.
func (s *State) ApplyRequestDiff(upd RequestDiffUpdate) {
	for i := range s.Views {
		frame := &s.Views[i]
		if frame.Kind != ViewRequestDiff || frame.RequestDiff == nil {
			continue
		}
		d := frame.RequestDiff
		if d.RequestID != upd.RequestID || d.Scope != upd.Scope {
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
		if d.Scope == "chain" {
			d.Scope = "local"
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
			DiffScope: d.Scope,
		}
	}
	return Action{Kind: ActionNone}
}

func (r *runner) launchRequestDiffFetch(detCtx context.Context, seq uint64, next pendingDetailAction) {
	reqID := next.action.RequestID
	scope := next.action.DiffScope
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

func renderRequestDiffBody(s *State, cur *ViewFrame, width, bodyHeight int) []styledLine {
	d := cur.RequestDiff
	if d == nil {
		return []styledLine{{text: "  Нет данных diff.", style: ansiDim}}
	}
	reqLabel := ShortID(d.RequestID)
	if d.ShortID > 0 {
		reqLabel = fmt.Sprintf("#%d (%s)", d.ShortID, reqLabel)
	}
	scopeLabel := "локальный diff"
	if d.Scope == "chain" {
		scopeLabel = "diff всей цепочки follow-up"
	}
	lines := []styledLine{
		{text: fmt.Sprintf(" DIFF ЗАДАЧИ %s · %s · Проект: %s", reqLabel, scopeLabel, SanitizeInline(d.ProjectName)), style: ansiBoldCyn},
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
			text:  "  Патч недоступен: " + SanitizeInline(p.UnavailableReason),
			style: ansiYellow,
		})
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
		toggle = "c локальный"
	}
	return Truncate(" ↑/↓ прокрутка · PgUp/Dn страница · "+toggle+" · Esc назад · r обновить · q выход", width)
}
