package tui

import (
	"fmt"
	"time"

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

// BuildInboxItems collects all open owner questions, pending/blocked plan
// approvals, and active technical blockers across active projects.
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
		idx = max(0, idx-1)
		in.LastIdx = idx
		in.SelectedKey = items[idx].Key
		in.clampScroll(len(items))
		return Action{Kind: ActionNone}
	case k.Code == KeyDown || matchRune(k, "jJоО"):
		idx = min(len(items)-1, idx+1)
		in.LastIdx = idx
		in.SelectedKey = items[idx].Key
		in.clampScroll(len(items))
		return Action{Kind: ActionNone}
	case k.Code == KeyPageUp:
		idx = max(0, idx-step)
		in.LastIdx = idx
		in.SelectedKey = items[idx].Key
		in.clampScroll(len(items))
		return Action{Kind: ActionNone}
	case k.Code == KeyPageDown:
		idx = min(len(items)-1, idx+step)
		in.LastIdx = idx
		in.SelectedKey = items[idx].Key
		in.clampScroll(len(items))
		return Action{Kind: ActionNone}
	case k.Code == KeyHome || matchRune(k, "gп"):
		in.LastIdx = 0
		in.SelectedKey = items[0].Key
		in.clampScroll(len(items))
		return Action{Kind: ActionNone}
	case k.Code == KeyEnd || matchRune(k, "GП"):
		in.LastIdx = len(items) - 1
		in.SelectedKey = items[in.LastIdx].Key
		in.clampScroll(len(items))
		return Action{Kind: ActionNone}
	case matchRune(k, "aAфФ"):
		if !s.WriteEnabled {
			return Action{Kind: ActionNone}
		}
		return s.openWriteModalForInboxItem(sel)
	case k.Code == KeyEnter:
		return s.openDetailForInboxItem(sel)
	}
	return Action{Kind: ActionNone}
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

func renderInboxBody(s *State, cur *ViewFrame, width, bodyHeight int, now time.Time) []styledLine {
	in := cur.Inbox
	if in == nil {
		return []styledLine{{text: "  Входящие недоступны.", style: ansiDim}}
	}
	items := s.BuildInboxItems()
	in.reconcileSelection(items)

	modeHint := "режим наблюдения (только чтение)"
	if s.WriteEnabled {
		modeHint = "режим записи (--write): a — ответить/решить с подтверждением"
	}
	out := []styledLine{
		{text: fmt.Sprintf(" ВХОДЯЩИЕ (%d) · %s", len(items), modeHint), style: ansiBoldYel},
	}
	if len(items) == 0 {
		out = append(out, styledLine{}, styledLine{
			text:  "  Открытых вопросов, согласований плана и блокировок сейчас нет.",
			style: ansiGreen,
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
		out = append(out, formatInboxItemLines(item, selected, s.WriteEnabled, width, s.Secret)...)
	}
	_ = now
	return padLinesToHeight(out, bodyHeight)
}

func formatInboxItemLines(item InboxItem, selected, writeEnabled bool, width int, secret string) []styledLine {
	prefix := "  "
	if selected {
		prefix = "> "
	}
	var badge, line2, style string
	switch item.Kind {
	case InboxQuestion:
		badge = "◆ ВОПРОС"
		style = ansiBoldYel
		line2 = "    " + SanitizeInline(RedactSecret(item.QuestionPreview, secret))
		if writeEnabled {
			line2 += " · [a: ответить]"
		}
	case InboxPlanApproval:
		ver := int64(0)
		if item.PlanApproval != nil {
			ver = item.PlanApproval.CurrentProposalVersion
		}
		badge = fmt.Sprintf("◆ ПЛАН v%d", ver)
		style = ansiBoldCyn
		line2 = "    Ожидает согласования плана (approve / revise / reject)"
		if writeEnabled {
			line2 += " · [a: решить]"
		}
	case InboxPlanBlocked:
		reason := ""
		if item.PlanApproval != nil && item.PlanApproval.BlockReasonCode != "" {
			reason = " (" + SanitizeInline(item.PlanApproval.BlockReasonCode) + ")"
		}
		badge = "! ПЛАН ЗАБЛОК."
		style = ansiBoldRed
		line2 = "    Исследование плана заблокировано" + reason
		if writeEnabled {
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
	line1 := fmt.Sprintf("%s%s · [%s] %s · %s · ждёт %s",
		prefix, badge,
		SanitizeInline(RedactSecret(item.ProjectName, secret)),
		ShortID(item.RequestID),
		SanitizeInline(RedactSecret(item.RequestGoal, secret)),
		wait,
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
