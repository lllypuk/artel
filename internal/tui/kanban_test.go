package tui

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

const (
	kanbanProjA = "aaaaaaaa-1111-4111-8111-111111111111"
	kanbanProjB = "bbbbbbbb-2222-4222-8222-222222222222"
	kanbanGoal1 = "11111111-aaaa-4aaa-8aaa-111111111111"
	kanbanGoal2 = "22222222-aaaa-4aaa-8aaa-222222222222"
	kanbanGoal3 = "33333333-aaaa-4aaa-8aaa-333333333333"
	kanbanGoal4 = "44444444-aaaa-4aaa-8aaa-444444444444"
	kanbanGoal5 = "55555555-aaaa-4aaa-8aaa-555555555555"
	kanbanReq1  = "10101010-1111-4111-8111-111111111111"
	kanbanReq2  = "20202020-2222-4222-8222-222222222222"
	kanbanReq3  = "30303030-3333-4333-8333-333333333333"
	kanbanReq4  = "40404040-4444-4444-8444-444444444444"
	kanbanReq5  = "50505050-5555-4555-8555-555555555555"
	kanbanReq6  = "60606060-6666-4666-8666-666666666666"
	kanbanCard1 = "c1111111-1111-4111-8111-111111111111"
	kanbanCard2 = "c2222222-2222-4222-8222-222222222222"
	kanbanCard3 = "c3333333-3333-4333-8333-333333333333"
	kanbanCard4 = "c4444444-4444-4444-8444-444444444444"
	kanbanCard5 = "c5555555-5555-4555-8555-555555555555"
	kanbanCard6 = "c6666666-6666-4666-8666-666666666666"
)

func i64Ptr(v int64) *int64 { return &v }

func sampleKanbanProjects() []store.KanbanProject {
	return []store.KanbanProject{
		{ID: kanbanProjA, Name: "Alpha", ReviewMode: domain.ReviewModeRevmux},
		{ID: kanbanProjB, Name: "Beta", ReviewMode: domain.ReviewModeCoordinator},
	}
}

func sampleKanbanGoalsReport(now time.Time) store.KanbanGoalsReport {
	asOf := now.Format(time.RFC3339Nano)
	devAct := &store.OverviewActivity{
		Kind:       "edit",
		Status:     "in_progress",
		ObservedAt: now.Add(-12 * time.Second).Format(time.RFC3339Nano),
		AgeMS:      12_000,
	}
	return store.KanbanGoalsReport{
		AsOf:     asOf,
		Projects: sampleKanbanProjects(),
		Goals: []store.KanbanGoalItem{
			{
				ID:             kanbanGoal1,
				ProjectID:      kanbanProjA,
				ProjectName:    "Alpha",
				Managed:        true,
				Title:          "Поиск по логам",
				Stage:          "idea",
				CurrentVersion: 0,
			},
			{
				ID:             kanbanGoal2,
				ProjectID:      kanbanProjA,
				ProjectName:    "Alpha",
				Managed:        true,
				Title:          "Автосборка эпика",
				Stage:          "research",
				CurrentVersion: 0,
				Research: &store.KanbanGoalResearch{
					AttemptID: "att-res-1",
					State:     domain.EpicResearchRunning,
					BaseSHA:   "9a8b7c6d5e4f",
					Current:   true,
				},
			},
			{
				ID:              kanbanGoal3,
				ProjectID:       kanbanProjA,
				ProjectName:     "Alpha",
				Managed:         true,
				Title:           "Живой канбан в TUI",
				Stage:           "awaiting_decision",
				CurrentVersion:  2,
				ApprovedVersion: 1,
				WorksSummary: store.KanbanGoalWorksSummary{
					ScopeTotal: 3, LinkedTotal: 3, FreshDone: 1, InProgress: 1, Todo: 1,
				},
			},
			{
				ID:              kanbanGoal4,
				ProjectID:       kanbanProjB,
				ProjectName:     "Beta",
				Managed:         true,
				Title:           "Почта и алерты",
				Stage:           "in_progress",
				CurrentVersion:  1,
				ApprovedVersion: 1,
				WorksSummary: store.KanbanGoalWorksSummary{
					ScopeTotal: 3, LinkedTotal: 3, FreshDone: 1, InProgress: 1, OpenQuestions: 1,
				},
				Works: []store.KanbanGoalWork{
					{
						DeliveryItemKey: "w1",
						RequestID:       strPtr(kanbanReq1),
						Running: &store.OverviewRunning{
							Participant:     kanbanCard1,
							Role:            "developer",
							ClaimID:         "cl-1",
							TurnPhase:       "running",
							Adapter:         strPtr("codex"),
							ConfiguredModel: strPtr("gpt-6"),
							ElapsedMS:       i64Ptr(45_000),
							LastActivity:    devAct,
						},
					},
				},
			},
			{
				ID:               kanbanGoal5,
				ProjectID:        kanbanProjA,
				ProjectName:      "Alpha",
				Managed:          true,
				Title:            "Базовый TUI 3А",
				Stage:            "works_completed",
				CompletionNotice: store.KanbanWorksCompletedNotice,
				CurrentVersion:   1,
				ApprovedVersion:  1,
				WorksSummary: store.KanbanGoalWorksSummary{
					ScopeTotal: 2, LinkedTotal: 2, FreshDone: 2, AllWorksCompleted: true, AcceptanceConfirmed: false,
				},
			},
		},
		Truncated: true,
		NextAfter: "5",
	}
}

func sampleKanbanTasksReport(now time.Time) store.KanbanTasksReport {
	asOf := now.Format(time.RFC3339Nano)
	devAct := &store.OverviewActivity{
		Kind:       "edit",
		Status:     "in_progress",
		ObservedAt: now.Add(-12 * time.Second).Format(time.RFC3339Nano),
		AgeMS:      12_000,
	}
	testAct := &store.OverviewActivity{
		Kind:       "execute",
		Status:     "in_progress",
		ObservedAt: now.Add(-4 * time.Second).Format(time.RFC3339Nano),
		AgeMS:      4_000,
	}
	return store.KanbanTasksReport{
		AsOf:     asOf,
		Projects: sampleKanbanProjects(),
		Tasks: []store.KanbanTaskItem{
			{
				ID:                   "req:" + kanbanReq6,
				Kind:                 "request",
				ProjectID:            kanbanProjA,
				ProjectName:          "Alpha",
				RequestID:            kanbanReq6,
				RequestGoal:          "Связка API канбана",
				RequestState:         "todo",
				GoalID:               strPtr(kanbanGoal3),
				GoalTitle:            strPtr("Живой канбан в TUI"),
				GoalCurrentVersion:   2,
				EffectiveGoalVersion: 1,
				Title:                "Связка API канбана",
				BoardStage:           "waiting",
				WaitReason:           "waiting_epic_dependencies",
				Queued: &store.KanbanQueued{
					Participant: domain.Coordinator,
					Role:        domain.Coordinator,
					QueueReason: "ready_for_slot",
				},
				EpicDependencies: []store.KanbanEpicDependency{
					{DeliveryItemKey: "item-a", Satisfied: false},
				},
			},
			{
				ID:                   "card:" + kanbanCard1,
				Kind:                 "card",
				ProjectID:            kanbanProjA,
				ProjectName:          "Alpha",
				RequestID:            kanbanReq1,
				RequestGoal:          "Живые колонки",
				RequestState:         "in_progress",
				GoalID:               strPtr(kanbanGoal3),
				GoalTitle:            strPtr("Живой канбан в TUI"),
				GoalCurrentVersion:   2,
				EffectiveGoalVersion: 2,
				CardID:               strPtr(kanbanCard1),
				CardTitle:            strPtr("Живые колонки TUI"),
				CardStage:            strPtr("development"),
				CardVersion:          2,
				Title:                "Живые колонки TUI",
				BoardStage:           "development",
				OpenQuestions:        1,
				Running: &store.OverviewRunning{
					Participant:     kanbanCard1,
					Role:            "developer",
					ClaimID:         "claim-1",
					TurnPhase:       "running",
					Adapter:         strPtr("codex"),
					ConfiguredModel: strPtr("gpt-6"),
					ElapsedMS:       i64Ptr(90_000),
					LastActivity:    devAct,
				},
			},
			{
				ID:           "card:" + kanbanCard2,
				Kind:         "card",
				ProjectID:    kanbanProjA,
				ProjectName:  "Alpha",
				RequestID:    kanbanReq2,
				RequestGoal:  "Узкий экран",
				RequestState: "in_progress",
				CardID:       strPtr(kanbanCard2),
				Title:        "Узкий экран",
				BoardStage:   "development",
				WaitReason:   "blocked",
				Blocked: &store.KanbanBlocker{
					Participant: kanbanCard2,
					Role:        "developer",
					BlockerKind: "agent_error",
				},
			},
			{
				ID:           "card:" + kanbanCard3,
				Kind:         "card",
				ProjectID:    kanbanProjA,
				ProjectName:  "Alpha",
				RequestID:    kanbanReq3,
				RequestGoal:  "Снимок файлов",
				RequestState: "in_progress",
				CardID:       strPtr(kanbanCard3),
				Title:        "Снимок файлов",
				BoardStage:   "review",
				ActiveReview: &store.OverviewReview{
					ID:      "rev-1",
					Round:   2,
					Profile: "hybrid",
					State:   domain.RequestReviewRunning,
				},
			},
			{
				ID:           "card:" + kanbanCard4,
				Kind:         "card",
				ProjectID:    kanbanProjB,
				ProjectName:  "Beta",
				RequestID:    kanbanReq4,
				RequestGoal:  "E2E приёмка",
				RequestState: "in_progress",
				CardID:       strPtr(kanbanCard4),
				Title:        "E2E приёмка",
				BoardStage:   "testing",
				Running: &store.OverviewRunning{
					Participant:  kanbanCard4,
					Role:         "developer",
					ClaimID:      "claim-4",
					TurnPhase:    "running",
					ElapsedMS:    i64Ptr(14_000),
					LastActivity: testAct,
				},
			},
			{
				ID:           "card:" + kanbanCard5,
				Kind:         "card",
				ProjectID:    kanbanProjB,
				ProjectName:  "Beta",
				RequestID:    kanbanReq5,
				RequestGoal:  "Релизный PR",
				RequestState: "in_progress",
				CardID:       strPtr(kanbanCard5),
				Title:        "Релизный PR",
				BoardStage:   "delivery",
				StageDetail:  "pull_request",
			},
			{
				ID:             "card:" + kanbanCard6,
				Kind:           "card",
				ProjectID:      kanbanProjA,
				ProjectName:    "Alpha",
				RequestID:      kanbanReq1,
				RequestGoal:    "Миграция v32",
				RequestState:   domain.RequestClosedExternal,
				CardID:         strPtr(kanbanCard6),
				Title:          "Миграция v32",
				BoardStage:     "closed_external",
				ClosedExternal: true,
			},
		},
		Truncated: true,
		NextAfter: "2:10:0",
	}
}

func TestKanbanNavigationPaginationAndBackPreservation(t *testing.T) {
	now := time.Date(2026, 12, 21, 14, 20, 0, 0, time.UTC)
	s := NewState("http://127.0.0.1:7331")
	s.ApplySnapshot(OverviewSnapshot{
		FetchedAt: now,
		Projects:  []ProjectOverview{{ID: kanbanProjA, Name: "Alpha"}, {ID: kanbanProjB, Name: "Beta"}},
	}, nil)

	openUpstreamAndDrillToGoal3(t, s, now)
	drillDownstreamPage2ToReportAndBack(t, s, now)
	verifyDownstreamFiltersAndBackToMain(t, s)
}

func openUpstreamAndDrillToGoal3(t *testing.T, s *State, now time.Time) {
	t.Helper()
	act := s.HandleKey(Key{Code: KeyRune, Rune: 'b'}, 24)
	if act.Kind != ActionFetchDetail || act.View != ViewKanbanGoals {
		t.Fatalf("expected ActionFetchDetail ViewKanbanGoals, got %+v", act)
	}
	s.ApplyKanbanGoals(KanbanGoalsUpdate{QueryKey: s.CurrentView().KanbanGoals.queryKey(0), Report: sampleKanbanGoalsReport(now), FetchedAt: now})
	s.HandleKey(Key{Code: KeyRight}, 24)
	s.HandleKey(Key{Code: KeyRight}, 24)
	g := s.CurrentView().KanbanGoals
	if g.ActiveCol != 2 || g.SelectedID != kanbanGoal3 {
		t.Fatalf("expected col 2 goal %s, got col=%d id=%s", kanbanGoal3, g.ActiveCol, g.SelectedID)
	}
	act = s.HandleKey(Key{Code: KeyEnter}, 24)
	if act.Kind != ActionFetchDetail || act.View != ViewKanbanTasks || act.GoalID != kanbanGoal3 {
		t.Fatalf("expected Downstream fetch for goal %s, got %+v", kanbanGoal3, act)
	}
	s.ApplyKanbanTasks(KanbanTasksUpdate{QueryKey: s.CurrentView().KanbanTasks.queryKey(0), Report: sampleKanbanTasksReport(now), FetchedAt: now})
}

func drillDownstreamPage2ToReportAndBack(t *testing.T, s *State, now time.Time) {
	t.Helper()
	act := s.HandleKey(Key{Code: KeyRune, Rune: ']'}, 24)
	if act.Kind != ActionFetchDetail || act.After != "2:10:0" {
		t.Fatalf("expected page 2 fetch with cursor 2:10:0, got %+v", act)
	}
	// Late page 1 response must be ignored!
	s.ApplyKanbanTasks(KanbanTasksUpdate{
		QueryKey:  fmt.Sprintf("tasks|%s|%s||%d", "", kanbanGoal3, store.DefaultKanbanTasksLimit),
		Report:    sampleKanbanTasksReport(now),
		FetchedAt: now,
	})
	if len(s.CurrentView().KanbanTasks.PageCursors) != 1 || s.CurrentView().KanbanTasks.After != "2:10:0" {
		t.Fatalf("late page 1 response corrupted page 2 state")
	}

	page2Tasks := store.KanbanTasksReport{
		AsOf:     now.Format(time.RFC3339Nano),
		Projects: sampleKanbanProjects(),
		Tasks: []store.KanbanTaskItem{
			{ID: "card:p2-a", Kind: "card", ProjectID: kanbanProjA, ProjectName: "Alpha", RequestID: kanbanReq1, Title: "Стр2 карта A", BoardStage: "development"},
			{ID: "card:p2-b", Kind: "card", ProjectID: kanbanProjA, ProjectName: "Alpha", RequestID: kanbanReq2, Title: "Стр2 карта B", BoardStage: "development"},
			{ID: "card:p2-c", Kind: "card", ProjectID: kanbanProjA, ProjectName: "Alpha", RequestID: kanbanReq3, Title: "Стр2 карта C", BoardStage: "development"},
		},
	}
	s.ApplyKanbanTasks(KanbanTasksUpdate{QueryKey: s.CurrentView().KanbanTasks.queryKey(0), Report: page2Tasks, FetchedAt: now})
	s.CurrentView().KanbanTasks.LastVisCards = 2
	s.HandleKey(Key{Code: KeyDown}, 24)
	s.HandleKey(Key{Code: KeyDown}, 24)
	kt := s.CurrentView().KanbanTasks
	if kt.SelectedID != "card:p2-c" || kt.ColScroll[1] != 1 {
		t.Fatalf("expected card:p2-c with scroll=1, got id=%s scroll=%v", kt.SelectedID, kt.ColScroll)
	}

	// Open Request details -> Report -> Esc -> Esc back to Downstream page 2.
	verifyDownstreamPage2DetailRoundTrip(t, s)
}

func verifyDownstreamPage2DetailRoundTrip(t *testing.T, s *State) {
	t.Helper()
	if act := s.HandleKey(Key{Code: KeyEnter}, 24); act.Kind != ActionFetchDetail || act.View != ViewRequest || act.RequestID != kanbanReq3 {
		t.Fatalf("expected ViewRequest for %s, got %+v", kanbanReq3, act)
	}
	if act := s.HandleKey(Key{Code: KeyRune, Rune: 't'}, 24); act.Kind != ActionFetchDetail || act.View != ViewRequestReport || act.RequestID != kanbanReq3 {
		t.Fatalf("expected ViewRequestReport, got %+v", act)
	}
	s.HandleKey(Key{Code: KeyEsc}, 24)
	backAct := s.HandleKey(Key{Code: KeyEsc}, 24)
	if backAct.Kind != ActionFetchDetail || backAct.View != ViewKanbanTasks || backAct.After != "2:10:0" || backAct.GoalID != kanbanGoal3 {
		t.Fatalf("Esc did not restore page 2 query: %+v", backAct)
	}
	kt := s.CurrentView().KanbanTasks
	if kt.SelectedID != "card:p2-c" || kt.ActiveCol != 1 || kt.ColScroll[1] != 1 || kt.pageNumber() != 2 {
		t.Fatalf("Esc lost Downstream state: id=%s col=%d scroll=%v page=%d", kt.SelectedID, kt.ActiveCol, kt.ColScroll, kt.pageNumber())
	}
}

func verifyDownstreamFiltersAndBackToMain(t *testing.T, s *State) {
	t.Helper()
	if prevAct := s.HandleKey(Key{Code: KeyRune, Rune: '['}, 24); prevAct.Kind != ActionFetchDetail || prevAct.After != "" || s.CurrentView().KanbanTasks.pageNumber() != 1 {
		t.Fatalf("expected previous page 1 fetch, got %+v", prevAct)
	}
	if allAct := s.HandleKey(Key{Code: KeyRune, Rune: 'a'}, 24); allAct.Kind != ActionFetchDetail || allAct.GoalID != "" {
		t.Fatalf("expected 'a' to clear goal filter, got %+v", allAct)
	}
	if filtAct := s.HandleKey(Key{Code: KeyRune, Rune: 'f'}, 24); filtAct.Kind != ActionFetchDetail || filtAct.ProjectID != kanbanProjA {
		t.Fatalf("expected 'f' to filter project Alpha, got %+v", filtAct)
	}
	if upAct := s.HandleKey(Key{Code: KeyEsc}, 24); upAct.Kind != ActionFetchDetail || upAct.View != ViewKanbanGoals {
		t.Fatalf("expected Esc back to ViewKanbanGoals, got %+v", upAct)
	}
	if s.CurrentView().KanbanGoals.ActiveCol != 2 || s.CurrentView().KanbanGoals.SelectedID != kanbanGoal3 {
		t.Fatalf("Esc lost Upstream selection: col=%d id=%s", s.CurrentView().KanbanGoals.ActiveCol, s.CurrentView().KanbanGoals.SelectedID)
	}
	s.HandleKey(Key{Code: KeyEsc}, 24)
	if s.CurrentView().Kind != ViewMain {
		t.Fatalf("expected Esc back to ViewMain, got %s", s.CurrentView().Kind)
	}
}

func TestKanbanPhaseChangeFollowsSelectionAndMarksUnconfirmedCompletion(t *testing.T) {
	now := time.Date(2026, 12, 21, 14, 20, 0, 0, time.UTC)
	s := NewState("http://127.0.0.1:7331")
	s.ApplySnapshot(OverviewSnapshot{FetchedAt: now}, nil)
	s.HandleKey(Key{Code: KeyRune, Rune: 't'}, 24)

	rep := sampleKanbanTasksReport(now)
	s.ApplyKanbanTasks(KanbanTasksUpdate{QueryKey: s.CurrentView().KanbanTasks.queryKey(0), Report: rep, FetchedAt: now})
	// Select card 1 in Разработка (col 1).
	s.HandleKey(Key{Code: KeyRight}, 24)
	if s.CurrentView().KanbanTasks.SelectedID != "card:"+kanbanCard1 || s.CurrentView().KanbanTasks.ActiveCol != 1 {
		t.Fatalf("expected card 1 in col 1, got id=%s col=%d", s.CurrentView().KanbanTasks.SelectedID, s.CurrentView().KanbanTasks.ActiveCol)
	}

	// Live refresh moves card 1 from development -> review and updates active agent/activity.
	updated := sampleKanbanTasksReport(now.Add(5 * time.Second))
	updated.Tasks[1].BoardStage = "review"
	updated.Tasks[1].Running = &store.OverviewRunning{
		Participant: domain.Coordinator,
		Role:        domain.Coordinator,
		ClaimID:     "claim-coord-2",
		TurnPhase:   "running",
		ElapsedMS:   i64Ptr(15_000),
		LastActivity: &store.OverviewActivity{
			Kind:       "search",
			Status:     "in_progress",
			ObservedAt: now.Add(3 * time.Second).Format(time.RFC3339Nano),
			AgeMS:      2_000,
		},
	}
	s.ApplyKanbanTasks(KanbanTasksUpdate{QueryKey: s.CurrentView().KanbanTasks.queryKey(0), Report: updated, FetchedAt: now.Add(5 * time.Second)})
	if s.CurrentView().KanbanTasks.SelectedID != "card:"+kanbanCard1 || s.CurrentView().KanbanTasks.ActiveCol != 2 {
		t.Fatalf("expected live refresh to follow card 1 to Review (col 2), got id=%s col=%d",
			s.CurrentView().KanbanTasks.SelectedID, s.CurrentView().KanbanTasks.ActiveCol)
	}
	plain := strings.Join(RenderPlainLines(s, 130, 34, now.Add(6*time.Second)), "\n")
	if !strings.Contains(plain, "Коорд.") || !strings.Contains(plain, "Поиск") {
		t.Fatalf("expected updated agent & 3A activity in rendered board:\n%s", plain)
	}

	// Unknown stage must surface explicitly in its own column rather than being hidden.
	updated.Tasks = append(updated.Tasks, store.KanbanTaskItem{
		ID: "card:weird", Kind: "card", ProjectID: kanbanProjA, ProjectName: "Alpha",
		RequestID: kanbanReq1, Title: "Странная стадия", BoardStage: "unknown", UnknownStage: true,
	})
	s.ApplyKanbanTasks(KanbanTasksUpdate{QueryKey: s.CurrentView().KanbanTasks.queryKey(0), Report: updated, FetchedAt: now.Add(6 * time.Second)})
	cols := buildTaskColumns(s.CurrentView().KanbanTasks.Tasks)
	if len(cols) != 7 || cols[6].id != "unknown" {
		t.Fatalf("expected 7th unknown-stage column, got %d cols", len(cols))
	}
}

func TestKanbanEmptyStatesBoardErrorAndSecretRedaction(t *testing.T) {
	now := time.Date(2026, 12, 21, 14, 20, 0, 0, time.UTC)
	secret := "artel-secret-token-xyz123"
	s := NewState("http://127.0.0.1:7331")
	s.Secret = secret
	s.ApplySnapshot(OverviewSnapshot{FetchedAt: now}, nil)

	// Board failure must not block returning to overview via Esc.
	s.HandleKey(Key{Code: KeyRune, Rune: 'b'}, 24)
	s.ApplyKanbanGoals(KanbanGoalsUpdate{QueryKey: s.CurrentView().KanbanGoals.queryKey(0), Err: ErrUnavailable})
	errFrame := strings.Join(RenderPlainLines(s, 100, 24, now), "\n")
	if !strings.Contains(errFrame, "Esc") || !strings.Contains(errFrame, "Не удалось загрузить") {
		t.Fatalf("expected clear error banner with Esc hint:\n%s", errFrame)
	}
	s.HandleKey(Key{Code: KeyEsc}, 24)
	if s.CurrentView().Kind != ViewMain {
		t.Fatalf("board failure blocked returning to overview")
	}

	// Empty goals page must still allow ←/→, a (all tasks), f, and Esc safely.
	s.HandleKey(Key{Code: KeyRune, Rune: 'b'}, 24)
	s.ApplyKanbanGoals(KanbanGoalsUpdate{
		QueryKey:  s.CurrentView().KanbanGoals.queryKey(0),
		Report:    store.KanbanGoalsReport{AsOf: now.Format(time.RFC3339Nano), Projects: []store.KanbanProject{}, Goals: []store.KanbanGoalItem{}},
		FetchedAt: now,
	})
	s.HandleKey(Key{Code: KeyRight}, 24)
	s.HandleKey(Key{Code: KeyEnter}, 24) // safe no-op on empty board
	emptyFrame := strings.Join(RenderPlainLines(s, 60, 24, now), "\n")
	if !strings.Contains(emptyFrame, "Целей по выбранному фильтру нет") {
		t.Fatalf("expected empty goals guidance:\n%s", emptyFrame)
	}

	// Secret and ANSI escape sequences in goal/task titles & file paths must be scrubbed.
	rep := store.KanbanGoalsReport{
		AsOf:     now.Format(time.RFC3339Nano),
		Projects: sampleKanbanProjects(),
		Goals: []store.KanbanGoalItem{{
			ID: kanbanGoal1, ProjectID: kanbanProjA, ProjectName: "Alpha",
			Title: "Утечка " + secret + " \x1b]0;BAD\x07", Stage: "idea",
		}},
	}
	s.ApplyKanbanGoals(KanbanGoalsUpdate{QueryKey: s.CurrentView().KanbanGoals.queryKey(0), Report: rep, FetchedAt: now})
	rawANSI := Render(s, 100, 24, now)
	if strings.Contains(rawANSI, secret) || strings.Contains(rawANSI, "BAD") {
		t.Fatalf("secret or OSC leaked into Kanban render: %q", rawANSI)
	}
	if !strings.Contains(rawANSI, "[СКРЫТО]") {
		t.Fatalf("expected [СКРЫТО] marker in redacted render")
	}
}

func TestKanbanFramesRenderingWideAndNarrow(t *testing.T) {
	now := time.Date(2026, 12, 21, 14, 20, 15, 0, time.UTC)
	fetched := now.Add(-5 * time.Second)
	s := NewState("http://127.0.0.1:7331")
	s.ApplySnapshot(OverviewSnapshot{
		FetchedAt: fetched,
		Projects:  []ProjectOverview{{ID: kanbanProjA, Name: "Alpha", ActiveCount: 2}, {ID: kanbanProjB, Name: "Beta", ActiveCount: 1}},
	}, nil)

	// 1. Upstream wide (130x30)
	s.HandleKey(Key{Code: KeyRune, Rune: 'b'}, 30)
	s.ApplyKanbanGoals(KanbanGoalsUpdate{QueryKey: s.CurrentView().KanbanGoals.queryKey(0), Report: sampleKanbanGoalsReport(fetched), FetchedAt: fetched})
	s.HandleKey(Key{Code: KeyRight}, 30)
	s.HandleKey(Key{Code: KeyRight}, 30) // select Согласование
	upWide := RenderPlainLines(s, 130, 30, now)
	upWideText := strings.Join(upWide, "\n")
	for _, want := range []string{"КАНБАН ЦЕЛЕЙ (Upstream)", "Идеи (1)", "Исследование (1)", "[Согласование (1)]", "В работе (1)", "Завершено / Архив (1)", "Счётчики и карточки относятся только к загруженной странице"} {
		if !strings.Contains(upWideText, want) {
			t.Fatalf("wide Upstream missing %q:\n%s", want, upWideText)
		}
	}
	// Check works_completed explicit non-acceptance notice when selected.
	s.HandleKey(Key{Code: KeyRight}, 30)
	s.HandleKey(Key{Code: KeyRight}, 30)
	upDoneText := strings.Join(RenderPlainLines(s, 130, 30, now), "\n")
	if !strings.Contains(upDoneText, store.KanbanWorksCompletedNotice) {
		t.Fatalf("works_completed goal missing explicit unconfirmed notice:\n%s", upDoneText)
	}
	s.HandleKey(Key{Code: KeyLeft}, 30)
	s.HandleKey(Key{Code: KeyLeft}, 30)

	// 2. Downstream wide (130x30) and narrow (60x26)
	s.HandleKey(Key{Code: KeyEnter}, 30)
	s.ApplyKanbanTasks(KanbanTasksUpdate{QueryKey: s.CurrentView().KanbanTasks.queryKey(0), Report: sampleKanbanTasksReport(fetched), FetchedAt: fetched})
	s.HandleKey(Key{Code: KeyRight}, 30) // select Разработка (card 1)
	downWide := RenderPlainLines(s, 130, 30, now)
	downWideText := strings.Join(downWide, "\n")
	for _, want := range []string{"КАНБАН ЗАДАЧ (Downstream)", "Ожидание (1)", "[Разработка (2)]", "Ревью (1)", "Проверка (1)", "Поставка (1)", "Готово (1)", "Живые колонки TUI", "Разраб.", "Правка"} {
		if !strings.Contains(downWideText, want) {
			t.Fatalf("wide Downstream missing %q:\n%s", want, downWideText)
		}
	}

	downNarrow := RenderPlainLines(s, 60, 26, now)
	downNarrowText := strings.Join(downNarrow, "\n")
	for _, want := range []string{"◀ Ожидание (1) │ [Разработка (2)] │ Ревью (1) ▶", "Живые колонки TUI", "Узкий экран"} {
		if !strings.Contains(downNarrowText, want) {
			t.Fatalf("narrow Downstream missing %q:\n%s", want, downNarrowText)
		}
	}
	for i, line := range downNarrow {
		if DisplayWidth(line) > 60 {
			t.Fatalf("narrow line %d exceeded 60 cols (%d): %q", i, DisplayWidth(line), line)
		}
	}

	// 3. Request details with active changed files snapshot (wide 110x32)
	s.HandleKey(Key{Code: KeyEnter}, 32)
	s.ApplyRequestDetail(RequestDetail{
		RequestID:   kanbanReq1,
		ProjectName: "Alpha",
		Loaded:      true,
		Request: &domain.Request{
			ID:        kanbanReq1,
			ProjectID: kanbanProjA,
			Goal:      "Живые колонки TUI",
			State:     "in_progress",
		},
		Cards: []domain.RequestCard{
			{ID: kanbanCard1, RequestID: kanbanReq1, Title: "Живые колонки TUI", State: "development", Version: 2},
		},
	})
	ctxKey := requestFilesContextKey(s, s.CurrentView().Request)
	s.ApplyRequestFiles(kanbanReq1, ctxKey, &RequestFilesSnapshot{
		ObservedAt:   fetched.Format(time.RFC3339Nano),
		ProjectID:    kanbanProjA,
		RequestID:    kanbanReq1,
		BaseRevision: "1111222233334444",
		HeadRevision: "aaaabbbbccccdddd",
		Available:    true,
		Incomplete:   true,
		Hidden:       true,
		Files:        []string{"internal/tui/kanban.go", "internal/tui/kanban_render.go"},
	}, fetched, nil)
	reqDetail := RenderPlainLines(s, 110, 32, now)
	reqDetailText := strings.Join(reqDetail, "\n")
	for _, want := range []string{"Изменённые файлы рабочей копии:", "internal/tui/kanban.go", "Снимок неполный", "5с назад"} {
		if !strings.Contains(reqDetailText, want) {
			t.Fatalf("request detail missing %q:\n%s", want, reqDetailText)
		}
	}

	if os.Getenv("ARTEL_PRINT_KANBAN_FRAMES") == "1" {
		fmt.Printf("=== 1. Upstream Kanban (130x30) ===\n%s\n\n", strings.Join(upWide, "\n"))
		fmt.Printf("=== 2. Downstream Kanban (130x30) ===\n%s\n\n", strings.Join(downWide, "\n"))
		fmt.Printf("=== 3. Downstream Narrow Single-Column (60x26) ===\n%s\n\n", strings.Join(downNarrow, "\n"))
		fmt.Printf("=== 4. Request Details with Live Workspace Files (110x32) ===\n%s\n", strings.Join(reqDetail, "\n"))
	}
}

type filesTestServer struct {
	t           *testing.T
	mu          sync.Mutex
	now         time.Time
	filesMode   string
	reqState    string
	cardVer     int64
	offline     atomic.Bool
	filesHits   atomic.Int32
	maxInFlight atomic.Int32
	curInFlight atomic.Int32
}

func (f *filesTestServer) serveHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		f.t.Errorf("non-GET method %s", r.Method)
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if f.offline.Load() {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	f.mu.Lock()
	st, cv, mode := f.reqState, f.cardVer, f.filesMode
	f.mu.Unlock()
	switch r.URL.Path {
	case "/v1/overview":
		_ = json.NewEncoder(w).Encode(store.OverviewReport{
			AsOf:     time.Now().UTC().Format(time.RFC3339Nano),
			Projects: []store.OverviewProject{{ID: kanbanProjA, Name: "Alpha", ReviewMode: domain.ReviewModeCoordinator, HasRequests: true, OpenCount: 1}},
			OpenRequests: []store.OverviewOpenRequest{{
				ID: kanbanReq1, ProjectID: kanbanProjA,
				Goal: "Живая проверка файлов", State: st, CardVersionSum: cv, CardsTotal: 1,
				CreatedAt: f.now.Format(time.RFC3339Nano),
			}},
			QueuedRequests: []store.OverviewOpenRequest{},
			DoneRequests:   []store.OverviewDoneRequest{},
			OpenQuestions:  []store.OverviewQuestion{},
			Blockers:       []store.OverviewBlocker{},
		})
	case "/v1/kanban/tasks":
		_ = json.NewEncoder(w).Encode(store.KanbanTasksReport{
			AsOf:     time.Now().UTC().Format(time.RFC3339Nano),
			Projects: sampleKanbanProjects(),
			Tasks: []store.KanbanTaskItem{{
				ID: "card:" + kanbanCard1, Kind: "card", ProjectID: kanbanProjA, ProjectName: "Alpha",
				RequestID: kanbanReq1, RequestGoal: "Живая проверка файлов", RequestState: st,
				CardID: strPtr(kanbanCard1), Title: "Файловая карточка", BoardStage: "development", CardVersion: cv,
			}},
		})
	case "/acp/v1/requests/" + kanbanReq1:
		_ = json.NewEncoder(w).Encode(domain.Request{
			ID: kanbanReq1, ProjectID: kanbanProjA, Goal: "Живая проверка файлов", State: st,
		})
	case "/acp/v1/requests/" + kanbanReq1 + "/cards":
		_ = json.NewEncoder(w).Encode(map[string]any{
			"items": []domain.RequestCard{{
				ID: kanbanCard1, RequestID: kanbanReq1, Title: "Файловая карточка", State: "development", Version: cv,
			}},
			"next_after": 0,
		})
	case "/v1/stats/requests/" + kanbanReq1:
		_ = json.NewEncoder(w).Encode(store.RequestMetricsReport{
			ProjectID: kanbanProjA, RequestID: kanbanReq1,
			Window: store.MetricsWindow{AsOf: time.Now().UTC().Format(time.RFC3339Nano)},
			Flow:   store.RequestFlow{State: st},
			Live: store.LiveMetrics{
				Running: []store.LiveRunningItem{}, Queued: []store.LiveQueuedItem{},
				WaitingForOwner: []store.LiveOwnerWaitItem{}, Blocked: []store.LiveBlockedItem{},
				DependencyWaiting: []store.LiveDependencyWaitItem{},
			},
		})
	case "/v1/kanban/requests/" + kanbanReq1 + "/files":
		f.serveFiles(w, mode)
	case "/acp/v1/events":
		_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{}, "has_more": false, "next_after": 0})
	default:
		_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{}, "next_after": 0})
	}
}

func (f *filesTestServer) serveFiles(w http.ResponseWriter, mode string) {
	n := f.curInFlight.Add(1)
	defer f.curInFlight.Add(-1)
	for {
		prev := f.maxInFlight.Load()
		if n <= prev || f.maxInFlight.CompareAndSwap(prev, n) {
			break
		}
	}
	f.filesHits.Add(1)
	snap := RequestFilesSnapshot{
		ObservedAt:   time.Now().UTC().Format(time.RFC3339Nano),
		ProjectID:    kanbanProjA,
		RequestID:    kanbanReq1,
		BaseRevision: "11112222",
		HeadRevision: "11112222",
		Available:    true,
		Files:        []string{},
	}
	switch mode {
	case "initial":
		snap.Files = []string{"alpha/first.go"}
	case "updated":
		snap.Files = []string{"alpha/first.go", "alpha/second.go"}
	case "unavailable":
		snap.Available = false
		snap.UnavailableReason = "workspace_timeout"
	}
	_ = json.NewEncoder(w).Encode(snap)
}

func TestRequestFilesLifecycleRateLimitLateDropAndDisconnectClear(t *testing.T) {
	fs := &filesTestServer{
		t:         t,
		now:       time.Now().UTC(),
		filesMode: "initial",
		reqState:  "in_progress",
		cardVer:   1,
	}
	srv := httptest.NewServer(http.HandlerFunc(fs.serveHTTP))
	defer srv.Close()

	client, err := NewClient(srv.URL, "owner-secret-token")
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer client.Close()

	scr := &recordingScreen{w: 110, h: 34}
	keys := make(chan Key, 16)
	resize := make(chan os.Signal, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	doneCh := make(chan error, 1)
	go func() {
		doneCh <- Run(ctx, client, scr, keys, resize, RunConfig{
			RefreshInterval:      60 * time.Millisecond,
			FilesRefreshInterval: 120 * time.Millisecond,
		})
	}()

	// Outside ViewRequest, files endpoint must NOT be called.
	waitForScreenText(t, scr, "Живая проверка файлов")
	keys <- Key{Code: KeyRune, Rune: 't'}
	waitForScreenText(t, scr, "КАНБАН ЗАДАЧ")
	time.Sleep(150 * time.Millisecond)
	if fs.filesHits.Load() != 0 {
		t.Fatalf("files endpoint called outside ViewRequest: hits=%d", fs.filesHits.Load())
	}

	// Open ViewRequest via Enter: initial file appears, then uncommitted update, then revert clean.
	keys <- Key{Code: KeyEnter}
	waitForScreenText(t, scr, "alpha/first.go")

	fs.mu.Lock()
	fs.filesMode = "updated"
	fs.mu.Unlock()
	waitForScreenText(t, scr, "alpha/second.go")

	fs.mu.Lock()
	fs.filesMode = "clean"
	fs.mu.Unlock()
	waitForScreenCond(t, scr, func(f string) bool {
		return strings.Contains(f, "Изменений относительно базы нет") && !strings.Contains(f, "alpha/first.go")
	})

	// Disconnect clears stale files; reconnect restores; version change clears & refreshes.
	fs.mu.Lock()
	fs.filesMode = "initial"
	fs.mu.Unlock()
	waitForScreenText(t, scr, "alpha/first.go")
	fs.offline.Store(true)
	waitForScreenCond(t, scr, func(f string) bool {
		return strings.Contains(f, "Связь потеряна") && !strings.Contains(f, "alpha/first.go")
	})
	fs.offline.Store(false)
	waitForScreenText(t, scr, "alpha/first.go")

	fs.mu.Lock()
	fs.cardVer = 2
	fs.filesMode = "unavailable"
	fs.mu.Unlock()
	waitForScreenCond(t, scr, func(f string) bool {
		return strings.Contains(f, "превышен таймаут чтения Git") && !strings.Contains(f, "alpha/first.go")
	})
	if fs.maxInFlight.Load() > 1 {
		t.Fatalf("expected at most 1 files request in flight, observed %d", fs.maxInFlight.Load())
	}

	keys <- Key{Code: KeyRune, Rune: 'q'}
	select {
	case err := <-doneCh:
		if err != nil {
			t.Fatalf("Run returned error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not exit on quit")
	}
}

func TestRequestFilesLateResponseRejectionAndArrowDecoding(t *testing.T) {
	// Verify CSI and SS3 Left/Right escape sequences decode properly.
	for _, tc := range []struct {
		raw  []byte
		want KeyCode
	}{
		{[]byte{0x1b, '[', 'C'}, KeyRight},
		{[]byte{0x1b, '[', 'D'}, KeyLeft},
		{[]byte{0x1b, 'O', 'C'}, KeyRight},
		{[]byte{0x1b, 'O', 'D'}, KeyLeft},
	} {
		got, n := parseOneKey(tc.raw)
		if got.Code != tc.want || n != len(tc.raw) {
			t.Fatalf("parseOneKey(%q) = (%v, %d), want (%v, %d)", tc.raw, got.Code, n, tc.want, len(tc.raw))
		}
	}

	// Verify ApplyRequestFiles drops a late response when attempt/version changed or request closed.
	now := time.Date(2026, 12, 21, 14, 25, 0, 0, time.UTC)
	s := NewState("http://127.0.0.1:7331")
	s.ApplySnapshot(OverviewSnapshot{FetchedAt: now}, nil)
	s.Views = append(s.Views, ViewFrame{
		Kind: ViewRequest,
		Request: &RequestDetail{
			RequestID:   kanbanReq1,
			ProjectName: "Alpha",
			Loaded:      true,
			Request:     &domain.Request{ID: kanbanReq1, ProjectID: kanbanProjA, Goal: "G", State: "in_progress"},
			Cards:       []domain.RequestCard{{ID: kanbanCard1, RequestID: kanbanReq1, Title: "C", State: "development", Version: 1}},
		},
	})
	oldCtx := requestFilesContextKey(s, s.CurrentView().Request)
	// Bump card version -> old context is now stale.
	s.ApplyRequestDetail(RequestDetail{
		RequestID:   kanbanReq1,
		ProjectName: "Alpha",
		Loaded:      true,
		Request:     &domain.Request{ID: kanbanReq1, ProjectID: kanbanProjA, Goal: "G", State: "in_progress"},
		Cards:       []domain.RequestCard{{ID: kanbanCard1, RequestID: kanbanReq1, Title: "C", State: "development", Version: 2}},
	})
	s.ApplyRequestFiles(kanbanReq1, oldCtx, &RequestFilesSnapshot{
		ObservedAt: now.Format(time.RFC3339Nano), ProjectID: kanbanProjA, RequestID: kanbanReq1,
		Available: true, Files: []string{"stale/file.go"},
	}, now, nil)
	if s.CurrentView().Request.Files != nil {
		t.Fatalf("late files response for old card version should have been dropped, got %+v", s.CurrentView().Request.Files)
	}

	// Done request must have empty context key and render no files section.
	s.ApplyRequestDetail(RequestDetail{
		RequestID:   kanbanReq1,
		ProjectName: "Alpha",
		Loaded:      true,
		Request:     &domain.Request{ID: kanbanReq1, ProjectID: kanbanProjA, Goal: "G", State: "done"},
	})
	if requestFilesContextKey(s, s.CurrentView().Request) != "" {
		t.Fatal("done request must return empty files context key")
	}
	doneText := strings.Join(RenderPlainLines(s, 100, 26, now), "\n")
	if strings.Contains(doneText, "Изменённые файлы рабочей копии") {
		t.Fatalf("done request should not display active workspace files section:\n%s", doneText)
	}
}

func waitForScreenText(t *testing.T, scr *recordingScreen, substr string) {
	t.Helper()
	waitForScreenCond(t, scr, func(f string) bool {
		return strings.Contains(f, substr)
	})
}

func waitForScreenCond(t *testing.T, scr *recordingScreen, pred func(string) bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if pred(scr.LastFrame()) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for screen condition; last frame:\n%s", scr.LastFrame())
}
