package tui

import (
	"fmt"

	"github.com/lllypuk/artel/internal/domain"
)

// InboxItemKind identifies one actionable or attention item in ViewInbox.
type InboxItemKind string

const (
	InboxQuestion     InboxItemKind = "question"
	InboxPlanApproval InboxItemKind = "plan_approval"
	InboxPlanBlocked  InboxItemKind = "plan_blocked"
	InboxBlocker      InboxItemKind = "blocker"
)

// InboxItem is a single entry in the owner Inbox view.
type InboxItem struct {
	Key             string
	Kind            InboxItemKind
	ProjectID       string
	ProjectName     string
	RequestID       string
	RequestGoal     string
	DecisionID      string
	QuestionPreview string
	PlanApproval    *domain.RequestPlanApproval
	Attention       *AttentionItem
	ElapsedMS       *int64
}

// InboxState tracks selection and scroll position in ViewInbox.
type InboxState struct {
	SelectedKey string
	LastIdx     int
	Scroll      int
	LastVisRows int
}

// BuildInboxItems collects open owner questions, pending/blocked plan
// approvals, and active technical blockers present in the currently loaded
// overview snapshot (when the snapshot is truncated, older entries outside the
// loaded page may be omitted).
func (s *State) BuildInboxItems() []InboxItem {
	var items []InboxItem
	for i := range s.Snapshot.Attention {
		a := s.Snapshot.Attention[i]
		if a.Kind != AttentionQuestion {
			continue
		}
		aCopy := a
		items = append(items, InboxItem{
			Key:             "q:" + a.RequestID + ":" + a.DecisionID,
			Kind:            InboxQuestion,
			ProjectID:       a.ProjectID,
			ProjectName:     a.ProjectName,
			RequestID:       a.RequestID,
			RequestGoal:     a.RequestGoal,
			DecisionID:      a.DecisionID,
			QuestionPreview: a.QuestionPreview,
			Attention:       &aCopy,
			ElapsedMS:       a.ElapsedMS,
		})
	}
	seenPlan := make(map[string]struct{})
	appendPlanRows := func(rows []RequestRow) {
		for _, r := range rows {
			if r.PlanApproval == nil || !r.PlanApproval.Required {
				continue
			}
			if _, dup := seenPlan[r.RequestID]; dup {
				continue
			}
			var kind InboxItemKind
			switch r.PlanApproval.Status {
			case domain.PlanApprovalAwaitingApproval:
				kind = InboxPlanApproval
			case domain.PlanApprovalResearchBlocked:
				kind = InboxPlanBlocked
			default:
				continue
			}
			seenPlan[r.RequestID] = struct{}{}
			pa := *r.PlanApproval
			items = append(items, InboxItem{
				Key:          string(kind) + ":" + r.RequestID,
				Kind:         kind,
				ProjectID:    r.ProjectID,
				ProjectName:  r.ProjectName,
				RequestID:    r.RequestID,
				RequestGoal:  r.Goal,
				PlanApproval: &pa,
				ElapsedMS:    r.ElapsedMS,
			})
		}
	}
	appendPlanRows(s.Snapshot.ActiveRequests)
	appendPlanRows(s.Snapshot.QueuedRequests)

	for i := range s.Snapshot.Attention {
		a := s.Snapshot.Attention[i]
		if a.Kind != AttentionBlocker {
			continue
		}
		aCopy := a
		items = append(items, InboxItem{
			Key:         "b:" + a.Key,
			Kind:        InboxBlocker,
			ProjectID:   a.ProjectID,
			ProjectName: a.ProjectName,
			RequestID:   a.RequestID,
			RequestGoal: a.RequestGoal,
			Attention:   &aCopy,
			ElapsedMS:   a.ElapsedMS,
		})
	}
	return items
}

func (in *InboxState) reconcileSelection(items []InboxItem) (InboxItem, int, bool) {
	if len(items) == 0 {
		in.SelectedKey = ""
		in.LastIdx = 0
		in.Scroll = 0
		return InboxItem{}, -1, false
	}
	if in.SelectedKey != "" {
		for i, item := range items {
			if item.Key == in.SelectedKey {
				in.LastIdx = i
				in.clampScroll(len(items))
				return item, i, true
			}
		}
	}
	idx := clampIndex(in.LastIdx, len(items))
	in.LastIdx = idx
	in.SelectedKey = items[idx].Key
	in.clampScroll(len(items))
	return items[idx], idx, true
}

func (in *InboxState) clampScroll(total int) {
	vis := max(1, in.LastVisRows)
	if in.LastIdx < in.Scroll {
		in.Scroll = in.LastIdx
	}
	if in.LastIdx >= in.Scroll+vis {
		in.Scroll = in.LastIdx - vis + 1
	}
	maxStart := max(0, total-vis)
	if in.Scroll > maxStart {
		in.Scroll = maxStart
	}
	if in.Scroll < 0 {
		in.Scroll = 0
	}
}

func (s *State) openInboxView() Action {
	in := &InboxState{}
	items := s.BuildInboxItems()
	in.reconcileSelection(items)
	s.Views = append(s.Views, ViewFrame{
		Kind:  ViewInbox,
		Inbox: in,
	})
	return Action{Kind: ActionNone}
}

func (s *State) handleInboxKey(k Key, pageHeight int) Action {
	cur := s.CurrentView()
	if isBackKey(k) {
		s.popView()
		return s.refreshActionForCurrentView()
	}
	in := cur.Inbox
	if in == nil {
		return Action{Kind: ActionNone}
	}
	items := s.BuildInboxItems()
	sel, idx, ok := in.reconcileSelection(items)
	if !ok {
		return Action{Kind: ActionNone}
	}
	step := max(1, in.LastVisRows)
	if step == 1 && pageHeight > 8 {
		step = max(1, pageHeight/3)
	}
	switch {
	case k.Code == KeyUp || matchRune(k, "kKлЛ"):
		in.selectIndex(items, idx-1)
		return Action{Kind: ActionNone}
	case k.Code == KeyDown || matchRune(k, "jJоО"):
		in.selectIndex(items, idx+1)
		return Action{Kind: ActionNone}
	case k.Code == KeyPageUp:
		in.selectIndex(items, idx-step)
		return Action{Kind: ActionNone}
	case k.Code == KeyPageDown:
		in.selectIndex(items, idx+step)
		return Action{Kind: ActionNone}
	case k.Code == KeyHome || matchRune(k, "gп"):
		in.selectIndex(items, 0)
		return Action{Kind: ActionNone}
	case k.Code == KeyEnd || matchRune(k, "GП"):
		in.selectIndex(items, len(items)-1)
		return Action{Kind: ActionNone}
	case matchRune(k, "aAфФ"):
		if !s.canWriteInboxItem(sel) {
			return Action{Kind: ActionNone}
		}
		return s.openWriteModalForInboxItem(sel)
	case k.Code == KeyEnter:
		return s.openDetailForInboxItem(sel)
	}
	return Action{Kind: ActionNone}
}

func (in *InboxState) selectIndex(items []InboxItem, idx int) {
	if len(items) == 0 {
		return
	}
	idx = clampIndex(idx, len(items))
	in.LastIdx = idx
	in.SelectedKey = items[idx].Key
	in.clampScroll(len(items))
}

func (s *State) openDetailForInboxItem(item InboxItem) Action {
	if item.Attention != nil {
		return s.activateMainRow(SelectableRow{Kind: "attention", Attention: item.Attention})
	}
	s.Views = append(s.Views, ViewFrame{
		Kind: ViewRequest,
		Request: &RequestDetail{
			RequestID:   item.RequestID,
			ProjectName: item.ProjectName,
		},
	})
	return Action{Kind: ActionFetchDetail, View: ViewRequest, RequestID: item.RequestID}
}

func renderInboxBody(s *State, cur *ViewFrame, width, bodyHeight int) []styledLine {
	in := cur.Inbox
	if in == nil {
		return []styledLine{{text: "  Входящие недоступны.", style: ansiDim}}
	}
	modeHint := "режим наблюдения (только чтение)"
	if s.WriteEnabled {
		modeHint = "режим записи (--write): a — ответить/решить с подтверждением"
	}
	if !s.HasSnapshot {
		out := []styledLine{
			{text: " ВХОДЯЩИЕ · " + modeHint, style: ansiBoldYel},
			{},
		}
		if s.Status == StatusDisconnected || s.Status == StatusAuthError {
			out = append(out, styledLine{
				text:  "  Данные обзора недоступны — невозможно определить открытые входящие.",
				style: ansiBoldRed,
			})
		} else {
			out = append(out, styledLine{
				text:  "  Загрузка данных обзора с arteld…",
				style: ansiYellow,
			})
		}
		return padLinesToHeight(out, bodyHeight)
	}
	items := s.BuildInboxItems()
	in.reconcileSelection(items)

	out := []styledLine{
		{text: fmt.Sprintf(" ВХОДЯЩИЕ (%d) · %s", len(items), modeHint), style: ansiBoldYel},
	}
	partial := s.Snapshot.AttentionTruncated || s.Snapshot.OpenTruncated || s.Snapshot.QueuedTruncated || s.Snapshot.AttentionUncertain
	if partial {
		out = append(out, styledLine{
			text:  " ! Показаны входящие из загруженного окна обзора (часть данных усечена).",
			style: ansiYellow,
		})
	}
	if len(items) == 0 {
		msg := "  Открытых вопросов, согласований плана и блокировок сейчас нет."
		style := ansiGreen
		if partial {
			msg = "  В загруженном окне входящих нет, но обзор усечён — часть запросов может ожидать за его пределами."
			style = ansiYellow
		}
		out = append(out, styledLine{}, styledLine{
			text:  msg,
			style: style,
		})
		return padLinesToHeight(out, bodyHeight)
	}
	visRows := max(1, (bodyHeight-len(out))/2)
	in.LastVisRows = visRows
	in.clampScroll(len(items))

	end := min(len(items), in.Scroll+visRows)
	for i := in.Scroll; i < end; i++ {
		item := items[i]
		selected := item.Key == in.SelectedKey
		out = append(out, formatInboxItemLines(item, selected, s.canWriteInboxItem(item), width, s.Secret)...)
	}
	return padLinesToHeight(out, bodyHeight)
}

func formatInboxItemLines(item InboxItem, selected, canWrite bool, width int, secret string) []styledLine {
	prefix := "  "
	if selected {
		prefix = "> "
	}
	var badge, line2, style string
	timePrefix := "ждёт "
	switch item.Kind {
	case InboxQuestion:
		badge = "◆ ВОПРОС"
		style = ansiBoldYel
		line2 = "    " + SanitizeInline(RedactSecret(item.QuestionPreview, secret))
		if canWrite {
			line2 += " · [a: ответить]"
		}
	case InboxPlanApproval:
		ver := int64(0)
		if item.PlanApproval != nil {
			ver = item.PlanApproval.CurrentProposalVersion
		}
		badge = fmt.Sprintf("◆ ПЛАН v%d", ver)
		style = ansiBoldCyn
		timePrefix = "возраст "
		line2 = "    Ожидает согласования плана (approve / revise / reject)"
		if canWrite {
			line2 += " · [a: решить]"
		}
	case InboxPlanBlocked:
		reason := ""
		if item.PlanApproval != nil && item.PlanApproval.BlockReasonCode != "" {
			reason = " (" + SanitizeInline(item.PlanApproval.BlockReasonCode) + ")"
		}
		badge = "! ПЛАН ЗАБЛОК."
		style = ansiBoldRed
		timePrefix = "возраст "
		line2 = "    Исследование плана заблокировано" + reason
		if canWrite {
			line2 += " · [a: повторить/отклонить]"
		}
	default:
		badge = "! БЛОК"
		style = ansiRed
		if item.Attention != nil {
			line2 = fmt.Sprintf("    %s · %s (просмотр)", SanitizeInline(item.Attention.Role), SanitizeInline(item.Attention.BlockerKind))
		}
	}
	wait := FormatDurationMS(item.ElapsedMS)
	line1 := fmt.Sprintf("%s%s · [%s] %s · %s · %s%s",
		prefix, badge,
		SanitizeInline(RedactSecret(item.ProjectName, secret)),
		ShortID(item.RequestID),
		SanitizeInline(RedactSecret(item.RequestGoal, secret)),
		timePrefix, wait,
	)
	if selected {
		style = ansiReverse
	}
	return []styledLine{
		{text: Truncate(line1, width), style: style},
		{text: Truncate(line2, width), style: ansiDim},
	}
}

func formatInboxFooter(writeEnabled bool, width int) string {
	var candidates []string
	if writeEnabled {
		candidates = []string{
			" ↑/↓ выбор · a ответить/решить · Enter подробнее · Esc назад · r обновить · ? · q",
			" ↑/↓ · a ответить · Enter детали · Esc назад · r · q",
		}
	} else {
		candidates = []string{
			" ↑/↓ выбор · Enter подробнее · Esc назад · r обновить · ? справка · q выход",
			" ↑/↓ · Enter детали · Esc назад · r · q",
		}
	}
	for _, c := range candidates {
		if DisplayWidth(c) <= width {
			return c
		}
	}
	return candidates[len(candidates)-1]
}
