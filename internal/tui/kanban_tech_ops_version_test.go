package tui

import (
	"strings"
	"testing"
	"time"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

func TestTUIHeaderAndHelpDisplayArtelVersion(t *testing.T) {
	now := time.Date(2026, 12, 29, 1, 0, 0, 0, time.UTC)
	s := NewState("https://127.0.0.1:7331")
	s.AppVersion = "v0.7.0"
	s.Status = StatusFresh

	lines := RenderPlainLines(s, 100, 24, now)
	if !strings.Contains(lines[0], "Artel — обзор всех проектов") {
		t.Fatalf("expected preserved overview header title on row 0, got %q", lines[0])
	}
	if !strings.Contains(lines[1], "v0.7.0") || !strings.Contains(lines[1], "только наблюдение") {
		t.Fatalf("expected Artel version and mode on header row 1, got %q", lines[1])
	}

	s.WriteEnabled = true
	linesWrite := RenderPlainLines(s, 100, 24, now)
	if !strings.Contains(linesWrite[1], "v0.7.0") || !strings.Contains(linesWrite[1], "режим записи (--write)") {
		t.Fatalf("expected Artel version and write mode on header row 1, got %q", linesWrite[1])
	}

	// Open help screen (?) and verify version is rendered there too.
	s.HandleKey(Key{Code: KeyRune, Rune: '?'}, 24)
	helpJoined := strings.Join(RenderPlainLines(s, 100, 30, now), "\n")
	if !strings.Contains(helpJoined, "Версия Artel: v0.7.0") {
		t.Fatalf("expected Artel version in help screen, got:\n%s", helpJoined)
	}
}

func TestKanbanRendersTechOpsAndDirectModeWithoutFictitiousCoordinator(t *testing.T) {
	now := time.Date(2026, 12, 29, 1, 5, 0, 0, time.UTC)
	s := NewState("https://127.0.0.1:7331")
	s.AppVersion = "v0.7.0"
	s.Status = StatusFresh
	s.openKanbanTasks("")

	directCardID := "c9999999-1111-4111-8111-111111111111"
	directReqID := "99999999-1111-4111-8111-111111111111"
	reviewCardID := "c8888888-1111-4111-8111-111111111111"
	reviewReqID := "88888888-1111-4111-8111-111111111111"

	rep := store.KanbanTasksReport{
		AsOf:     now.Format(time.RFC3339Nano),
		Projects: sampleKanbanProjects(),
		Tasks: []store.KanbanTaskItem{
			{
				ID:               "card:" + directCardID,
				Kind:             "card",
				ProjectID:        kanbanProjA,
				ProjectName:      "Alpha",
				RequestID:        directReqID,
				RequestGoal:      "Починить парсер конфигов",
				RequestState:     "in_progress",
				ExecutionMode:    domain.ExecutionModeDirect,
				CardID:           &directCardID,
				CardTitle:        strPtr("Починить парсер конфигов"),
				CardStage:        strPtr("review"),
				CardVersion:      3,
				CardReviewStatus: domain.CardReviewStatusPendingReview,
				ResponsibleRole:  "orchestrator",
				ResponsibleActor: "arteld",
				Title:            "Починить парсер конфигов",
				BoardStage:       "testing",
				StageDetail:      "candidate_check",
				ActiveTechOp: &domain.KanbanTechOpSummary{
					ID:        "11111111-2222-4333-8444-555555555555",
					Kind:      domain.TechOpKindCandidateCheck,
					Status:    domain.TechOpStatusRunning,
					AttemptNo: 1,
				},
			},
			{
				ID:               "card:" + reviewCardID,
				Kind:             "card",
				ProjectID:        kanbanProjA,
				ProjectName:      "Alpha",
				RequestID:        reviewReqID,
				RequestGoal:      "Кандидатское ревью",
				RequestState:     "in_progress",
				ExecutionMode:    domain.ExecutionModeCoordinator,
				CardID:           &reviewCardID,
				CardTitle:        strPtr("Кандидатское ревью"),
				CardStage:        strPtr("review"),
				CardVersion:      3,
				CardReviewStatus: domain.CardReviewStatusPendingReview,
				ResponsibleRole:  domain.Coordinator,
				ResponsibleActor: domain.Coordinator,
				Title:            "Кандидатское ревью",
				BoardStage:       "review",
				StageDetail:      "candidate_review",
				ActiveTechOp: &domain.KanbanTechOpSummary{
					ID:        "22222222-3333-4444-8555-666666666666",
					Kind:      domain.TechOpKindCandidateReview,
					Status:    domain.TechOpStatusQueued,
					AttemptNo: 2,
				},
			},
		},
	}

	s.ApplyKanbanTasks(KanbanTasksUpdate{Report: rep, FetchedAt: now})
	// Select the direct-mode task (in Проверка column).
	kt := s.CurrentView().KanbanTasks
	kt.SelectedID = "card:" + directCardID
	kt.reconcileSelection()

	rendered := strings.Join(RenderPlainLines(s, 140, 28, now), "\n")
	if !strings.Contains(rendered, "Проверка кандидата") {
		t.Fatalf("expected active candidate_check label in Kanban, got:\n%s", rendered)
	}
	if !strings.Contains(rendered, "Ревью кандидата") {
		t.Fatalf("expected active candidate_review label in Kanban, got:\n%s", rendered)
	}
	if !strings.Contains(rendered, "[direct]") || !strings.Contains(rendered, "отв.: система") {
		t.Fatalf("expected [direct] badge and orchestrator responsible label ('отв.: система'), got:\n%s", rendered)
	}
	if strings.Contains(rendered, "отв.: коорд") {
		t.Fatalf("direct task preview must NEVER show fictitious coordinator, got:\n%s", rendered)
	}

	// Switch to Request -> RequestCard tree view (v): direct single-card request must NOT duplicate its hidden child card.
	kt.toggleGroupByRequest()
	_, rows := kt.buildTreeRows()
	directRows := 0
	for _, r := range rows {
		if r.RequestID == directReqID {
			directRows++
			if r.Kind != "request" {
				t.Fatalf("direct single-card request should not render duplicate child card row in tree view: %+v", r)
			}
		}
	}
	if directRows != 1 {
		t.Fatalf("expected exactly 1 tree row for direct single-card request, got %d", directRows)
	}

	// Regression (#455): switching to tree view (v) while the SECOND direct request is selected
	// must land on req:<second>, never jumping to the first request.
	directCard2 := "c7777777-1111-4111-8111-111111111111"
	directReq2 := "77777777-1111-4111-8111-111111111111"
	repTwo := store.KanbanTasksReport{
		AsOf:     now.Format(time.RFC3339Nano),
		Projects: sampleKanbanProjects(),
		Tasks: []store.KanbanTaskItem{
			rep.Tasks[0],
			{
				ID:               "card:" + directCard2,
				Kind:             "card",
				ProjectID:        kanbanProjA,
				ProjectName:      "Alpha",
				RequestID:        directReq2,
				RequestGoal:      "Вторая прямая задача",
				RequestState:     "in_progress",
				ExecutionMode:    domain.ExecutionModeDirect,
				CardID:           &directCard2,
				CardTitle:        strPtr("Вторая прямая задача"),
				CardStage:        strPtr("development"),
				CardVersion:      2,
				ResponsibleRole:  "developer",
				ResponsibleActor: directCard2,
				Title:            "Вторая прямая задача",
				BoardStage:       "development",
				StageDetail:      "development",
			},
		},
	}
	s2 := NewState("https://127.0.0.1:7331")
	s2.Status = StatusFresh
	s2.openKanbanTasks("")
	s2.ApplyKanbanTasks(KanbanTasksUpdate{Report: repTwo, FetchedAt: now})
	kt2 := s2.CurrentView().KanbanTasks
	kt2.SelectedID = "card:" + directCard2
	kt2.reconcileSelection()
	kt2.toggleGroupByRequest()
	if kt2.TreeSelectedKey != "req:"+directReq2 {
		t.Fatalf("expected v toggle from 2nd direct card to select req:%s, got %q", directReq2, kt2.TreeSelectedKey)
	}
}

func TestKanbanReviewBudgetBadgeHidesExhaustedWhenActiveOrPassed(t *testing.T) {
	noop := func(string) {}
	activeItem := store.KanbanTaskItem{
		ActiveReview: &store.OverviewReview{Round: 5, State: domain.RequestReviewRunning},
		LatestReview: &store.OverviewReview{Round: 5, State: domain.RequestReviewRunning},
		ReviewBudget: &domain.KanbanReviewBudgetSummary{ConsumedRounds: 5, EffectiveMaxRounds: 5, Exhausted: true},
	}
	if got := appendTaskSecondaryReviewBadge(activeItem, nil, noop); len(got) != 0 {
		t.Fatalf("standalone active final review must not show exhausted limit badge, got %v", got)
	}
	passedItem := store.KanbanTaskItem{
		LatestReview: &store.OverviewReview{Round: 5, State: domain.RequestReviewPassed},
		ReviewBudget: &domain.KanbanReviewBudgetSummary{ConsumedRounds: 5, EffectiveMaxRounds: 5, Exhausted: true},
	}
	if got := appendTaskSecondaryReviewBadge(passedItem, nil, noop); len(got) != 0 {
		t.Fatalf("passed final review awaiting close must not show exhausted limit badge, got %v", got)
	}
	failedItem := store.KanbanTaskItem{
		LatestReview: &store.OverviewReview{Round: 5, State: domain.RequestReviewFailed},
		ReviewBudget: &domain.KanbanReviewBudgetSummary{ConsumedRounds: 5, EffectiveMaxRounds: 5, Exhausted: true},
	}
	if got := appendTaskSecondaryReviewBadge(failedItem, nil, noop); len(got) != 1 || got[0] != "[Ревью 5/5 · лимит]" {
		t.Fatalf("exhausted failed review should show limit badge, got %v", got)
	}
	pausedItem := store.KanbanTaskItem{
		LatestReview: &store.OverviewReview{Round: 5, State: domain.RequestReviewFailed},
		ReviewBudget: &domain.KanbanReviewBudgetSummary{ConsumedRounds: 5, EffectiveMaxRounds: 5, Exhausted: true, PauseMode: domain.ReviewPauseModePaused},
	}
	if got := appendTaskSecondaryReviewBadge(pausedItem, nil, noop); len(got) != 1 || got[0] != "[Ревью 5/5 · пауза]" {
		t.Fatalf("paused review should show pause badge, got %v", got)
	}
}
