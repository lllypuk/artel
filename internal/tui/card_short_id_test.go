package tui

import (
	"strings"
	"testing"
	"time"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

func TestKanbanUniqueCardShortIDsPreviewTreeDiffAndRequestDetails(t *testing.T) {
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	s := NewState("http://127.0.0.1:7331")
	s.Status = StatusFresh
	s.HasSnapshot = true
	_ = s.openKanbanTasks("")
	kt := s.CurrentView().KanbanTasks

	c1, c2, cDir := kanbanCard1, kanbanCard2, "cccccccc-cccc-4ccc-8ccc-cccccccccccc"
	s.ApplyKanbanTasks(KanbanTasksUpdate{
		QueryKey: kt.queryKey(0), FetchedAt: now,
		Report: store.KanbanTasksReport{
			AsOf: now.Format(time.RFC3339Nano), Projects: sampleKanbanProjects(),
			Tasks: []store.KanbanTaskItem{
				{
					ID: "card:" + c1, Kind: "card", ProjectID: kanbanProjA, ProjectName: "Alpha",
					RequestID: kanbanReq1, RequestShortID: 27, RequestGoal: "Epic feature", RequestState: "in_progress",
					CardID: &c1, CardShortID: 28, Title: "SD11", BoardStage: "development", StageDetail: "development",
				},
				{
					ID: "card:" + c2, Kind: "card", ProjectID: kanbanProjA, ProjectName: "Alpha",
					RequestID: kanbanReq1, RequestShortID: 27, RequestGoal: "Epic feature", RequestState: "in_progress",
					CardID: &c2, CardShortID: 29, Title: "SD12", BoardStage: "development", StageDetail: "development",
				},
				{
					ID: "req:" + kanbanReq2, Kind: "request", ProjectID: kanbanProjA, ProjectName: "Alpha",
					RequestID: kanbanReq2, RequestShortID: 30, RequestGoal: "Awaiting plan", RequestState: "todo",
					Title: "Awaiting plan", BoardStage: "waiting", StageDetail: "todo",
				},
				{
					ID: "card:" + cDir, Kind: "card", ProjectID: kanbanProjA, ProjectName: "Alpha",
					RequestID: kanbanReq3, RequestShortID: 31, RequestGoal: "Direct hotfix", RequestState: "in_progress",
					ExecutionMode: domain.ExecutionModeDirect,
					CardID:        &cDir, CardShortID: 0, Title: "Direct hotfix", BoardStage: "development", StageDetail: "development",
				},
			},
		},
	})

	// 1. Kanban board shows unique card #28 / #29 (NO duplicate #27 on cards),
	// fallback #30 on cardless request, and #31 on direct task.
	board := strings.Join(RenderPlainLines(s, 140, 28, now), "\n")
	for _, want := range []string{"#28 SD11", "#29 SD12", "#30 Awaiting plan", "#31 Direct hotfix"} {
		if !strings.Contains(board, want) {
			t.Fatalf("kanban board missing %q:\n%s", want, board)
		}
	}
	if strings.Contains(board, "#27 SD11") || strings.Contains(board, "#27 SD12") {
		t.Fatalf("kanban cards must not duplicate parent request #27:\n%s", board)
	}

	// Move to development column (col 1) where #28 SD11 is selected: preview shows BOTH #28 SD11 and parent запрос #27!
	_ = s.HandleKey(Key{Code: KeyRight}, 28)
	boardSel := strings.Join(RenderPlainLines(s, 140, 28, now), "\n")
	if !strings.Contains(boardSel, "Выбрано: #28 SD11") || !strings.Contains(boardSel, "запрос #27 ("+ShortID(kanbanReq1)+")") {
		t.Fatalf("selection preview must show card #28 and parent request #27:\n%s", boardSel)
	}

	// 2. Pressing 'd' on card #28 opens parent request #27 diff.
	diffAct := s.HandleKey(Key{Code: KeyRune, Rune: 'd'}, 28)
	if diffAct.Kind != ActionFetchDetail || diffAct.View != ViewRequestDiff || diffAct.RequestID != kanbanReq1 {
		t.Fatalf("expected 'd' on card #28 to open parent request diff, got %+v", diffAct)
	}
	if s.CurrentView().RequestDiff == nil || s.CurrentView().RequestDiff.ShortID != 27 {
		t.Fatalf("expected diff view ShortID=27 (parent request), got %+v", s.CurrentView().RequestDiff)
	}
	_ = s.HandleKey(Key{Code: KeyEsc}, 28)

	// 3. Tree view ('v') shows parent #27 and child rows #28 SD11, #29 SD12, with both #27 and #28 in tree preview.
	_ = s.HandleKey(Key{Code: KeyRune, Rune: 'v'}, 28)
	tree := strings.Join(RenderPlainLines(s, 140, 28, now), "\n")
	for _, want := range []string{"#27 Epic feature", "#28 SD11", "#29 SD12", "Запрос #27 (" + ShortID(kanbanReq1) + ")", "Карточка: #28 SD11"} {
		if !strings.Contains(tree, want) {
			t.Fatalf("kanban tree missing %q:\n%s", want, tree)
		}
	}

	// 4. Request detail view shows parent #27 in header and card #28/#29 in cards list.
	_ = s.openRequestFromKanbanTask(kt.Tasks[0], false)
	s.ApplyRequestDetail(RequestDetail{
		RequestID: kanbanReq1, ProjectName: "Alpha", Loaded: true,
		Request: &domain.Request{
			ID: kanbanReq1, ShortID: 27, ProjectID: kanbanProjA,
			Goal: "Epic feature", State: "in_progress",
		},
		Cards: []domain.RequestCard{
			{ID: c1, ShortID: 28, RequestID: kanbanReq1, Title: "SD11", State: "development"},
			{ID: c2, ShortID: 29, RequestID: kanbanReq1, Title: "SD12", State: "development"},
		},
	})
	reqView := strings.Join(RenderPlainLines(s, 120, 28, now), "\n")
	for _, want := range []string{"ДЕТАЛИ ЗАПРОСА #27 (" + ShortID(kanbanReq1) + ")", "#28 SD11", "#29 SD12"} {
		if !strings.Contains(reqView, want) {
			t.Fatalf("request detail missing %q:\n%s", want, reqView)
		}
	}
}

func TestKanbanNarrowSelectionPreviewPreservesParentShortIDWithLongTitle(t *testing.T) {
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	s := NewState("http://127.0.0.1:7331")
	s.Status = StatusFresh
	s.HasSnapshot = true
	_ = s.openKanbanTasks("")
	kt := s.CurrentView().KanbanTasks

	c1 := kanbanCard1
	longTitle := "Очень длинное название карточки больше восьмидесяти символов для проверки сохранения номера родительского запроса на узком экране"
	s.ApplyKanbanTasks(KanbanTasksUpdate{
		QueryKey: kt.queryKey(0), FetchedAt: now,
		Report: store.KanbanTasksReport{
			AsOf: now.Format(time.RFC3339Nano), Projects: sampleKanbanProjects(),
			Tasks: []store.KanbanTaskItem{{
				ID: "card:" + c1, Kind: "card", ProjectID: kanbanProjA, ProjectName: "LongProjectNameAlpha",
				RequestID: kanbanReq1, RequestShortID: 27, RequestGoal: "Epic feature", RequestState: "in_progress",
				CardID: &c1, CardShortID: 28, Title: longTitle, BoardStage: "development", StageDetail: "development",
			}},
		},
	})
	narrow := strings.Join(RenderPlainLines(s, 80, 24, now), "\n")
	if !strings.Contains(narrow, "Выбрано: #28") || !strings.Contains(narrow, "запрос #27 ("+ShortID(kanbanReq1)+")") {
		t.Fatalf("80-col narrow selection preview clipped card #28 or parent #27:\n%s", narrow)
	}
}
