package tui

import (
	"strings"
	"testing"
	"time"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

func TestKanbanShortIDDeliveryStageAndUnfrozenDoneTransition(t *testing.T) {
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	s := NewState("http://127.0.0.1:7331")
	s.Status = StatusFresh
	s.HasSnapshot = true
	_ = s.openKanbanTasks("")
	kt := s.CurrentView().KanbanTasks

	makeItem := func(id string, shortID int64, title, stage string) store.KanbanTaskItem {
		return store.KanbanTaskItem{
			ID: "req:" + id, Kind: "request", ProjectID: kanbanProjA, ProjectName: "Alpha",
			RequestID: id, RequestShortID: shortID, RequestGoal: title, RequestState: "done",
			Title: title, BoardStage: "done", StageDetail: "done", DeliveryStage: stage,
		}
	}

	s.ApplyKanbanTasks(KanbanTasksUpdate{
		QueryKey: kt.queryKey(0), FetchedAt: now,
		Report: store.KanbanTasksReport{
			AsOf: now.Format(time.RFC3339Nano), Projects: sampleKanbanProjects(),
			Tasks: []store.KanbanTaskItem{
				makeItem(kanbanReq1, 11, "Локальная задача", domain.KanbanDeliveryStageLocal),
				makeItem(kanbanReq2, 12, "Проверенная задача", domain.KanbanDeliveryStageVerified),
				makeItem(kanbanReq3, 13, "Поставленная задача", domain.KanbanDeliveryStageDelivered),
			},
		},
	})
	frame := Render(s, 120, 28, now)
	for _, want := range []string{"#11", "#12", "#13", "Готово (локально)", "Проверено (локально)", "Поставлено"} {
		if !strings.Contains(frame, want) {
			t.Fatalf("kanban frame missing %q:\n%s", want, frame)
		}
	}
	// Tree mode (Запросы -> Карточки) MUST also display delivery stages on done request rows.
	_ = s.HandleKey(Key{Code: KeyRune, Rune: 'v'}, 28)
	treeFrame := Render(s, 120, 28, now)
	for _, want := range []string{"#11", "#12", "#13", "Готово (локально)", "Проверено (локально)", "Поставлено"} {
		if !strings.Contains(treeFrame, want) {
			t.Fatalf("kanban tree frame missing %q:\n%s", want, treeFrame)
		}
	}
	_ = s.HandleKey(Key{Code: KeyRune, Rune: 'v'}, 28)

	// Open ViewRequest for #11 (currently local), then simulate post-done delivery
	// arriving directly via GET /acp/v1/requests/{id} meta poll (ApplyRequestDetailMeta)
	// WITHOUT requiring any Kanban poll -> ViewRequest updates to Поставлено without restart!
	_ = s.openRequestFromKanbanTask(kt.Tasks[0])
	s.ApplyRequestDetail(RequestDetail{
		RequestID: kanbanReq1, ProjectName: "Alpha", Loaded: true,
		Request: &domain.Request{
			ID: kanbanReq1, ShortID: 11, ProjectID: kanbanProjA,
			Goal: "Локальная задача", State: "done", DeliveryStage: domain.KanbanDeliveryStageLocal,
		},
	})
	reqFrameBefore := Render(s, 120, 24, now)
	if !strings.Contains(reqFrameBefore, "#11") || !strings.Contains(reqFrameBefore, "Реализовано локально") {
		t.Fatalf("expected #11 + local delivery status before delivery:\n%s", reqFrameBefore)
	}

	s.ApplyRequestDetailMeta(kanbanReq1, &domain.Request{
		ID: kanbanReq1, ShortID: 11, ProjectID: kanbanProjA,
		Goal: "Локальная задача", State: "done", DeliveryStage: domain.KanbanDeliveryStageDelivered,
	})
	reqFrameAfter := Render(s, 120, 24, now.Add(5*time.Second))
	if !strings.Contains(reqFrameAfter, "Поставлено") {
		t.Fatalf("done->delivered transition via ApplyRequestDetailMeta did not update open ViewRequest:\n%s", reqFrameAfter)
	}

	// Also verify doneRequestCache strips DeliveryStage so cached entries never freeze it.
	c := &Client{}
	c.storeDoneRequestDetail(RequestDetail{
		RequestID: kanbanReq1, ProjectName: "Alpha", Loaded: true, DeliveryStage: domain.KanbanDeliveryStageLocal,
		Request: &domain.Request{ID: kanbanReq1, State: "done"},
		Metrics: &store.RequestMetricsReport{Flow: store.RequestFlow{State: "done"}},
	})
	if cached, ok := c.cachedDoneRequestDetail(kanbanReq1, "Alpha"); !ok || cached.DeliveryStage != "" {
		t.Fatalf("doneRequestCache must not freeze DeliveryStage: ok=%v stage=%q", ok, cached.DeliveryStage)
	}
}
