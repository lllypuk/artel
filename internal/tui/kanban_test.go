package tui

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lllypuk/artel/internal/localtest"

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
				WaitReason:           "epic_dependency",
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
				Blocked: &store.KanbanBlocker{
					Participant: kanbanCard2,
					Role:        "developer",
					BlockerKind: "setup_failure",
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
	// Use distinct ObservedAt (7s ago) vs receipt fetchedAt (5s ago) to confirm
	// clock time and age come from ObservedAt, not HTTP receipt time.
	obsTime := now.Add(-7 * time.Second)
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
		ObservedAt:   obsTime.Format(time.RFC3339Nano),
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
	for _, want := range []string{"Изменённые файлы рабочей копии:", "internal/tui/kanban.go", "Снимок неполный", "14:20:08 (7с назад)"} {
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
	t            *testing.T
	mu           sync.Mutex
	now          time.Time
	filesMode    string
	reqState     string
	cardVer      int64
	epicVer      int64
	overviewHits atomic.Int32
	offline      atomic.Bool
	filesHits    atomic.Int32
	maxInFlight  atomic.Int32
	curInFlight  atomic.Int32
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
	st, cv, ev, mode := f.reqState, f.cardVer, f.epicVer, f.filesMode
	f.mu.Unlock()
	switch r.URL.Path {
	case "/v1/overview":
		f.overviewHits.Add(1)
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
		req := domain.Request{
			ID: kanbanReq1, ProjectID: kanbanProjA, Goal: "Живая проверка файлов", State: st,
		}
		if ev >= 0 {
			req.EpicWork = &domain.EpicWork{GoalID: kanbanGoal3, Version: ev}
		}
		_ = json.NewEncoder(w).Encode(req)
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
		snap.UnavailableReason = "timeout"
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
		epicVer:   1,
	}
	srv := localtest.NewServer(t, http.HandlerFunc(fs.serveHTTP))
	defer srv.Close()

	client, err := NewClient(localtest.Daemon(t, srv.URL), "owner-secret-token")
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
			RefreshInterval:      50 * time.Millisecond,
			FilesRefreshInterval: 260 * time.Millisecond,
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

	// Open ViewRequest via Enter: initial file appears, and overview ticks inside
	// FilesRefreshInterval must not trigger extra /files requests (docs+tests-3).
	keys <- Key{Code: KeyEnter}
	waitForScreenText(t, scr, "alpha/first.go")
	hitsAfterFirst := fs.filesHits.Load()
	ovBefore := fs.overviewHits.Load()
	deadline := time.Now().Add(200 * time.Millisecond)
	for fs.overviewHits.Load() <= ovBefore && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if fs.overviewHits.Load() <= ovBefore {
		t.Fatal("expected overview refresh inside FilesRefreshInterval")
	}
	if got := fs.filesHits.Load(); got != hitsAfterFirst {
		t.Fatalf("overview tick inside FilesRefreshInterval triggered extra /files fetch: before=%d after=%d", hitsAfterFirst, got)
	}

	// Uncommitted change adds alpha/second.go without HEAD changing; rate-limited refresh picks it up.
	fs.mu.Lock()
	fs.filesMode = "updated"
	fs.mu.Unlock()
	waitForScreenText(t, scr, "alpha/second.go")

	// Epic work version suspension (1 -> 0) without overview fingerprint change
	// must invalidate stale pre-suspension files via fresh GetRequest (adversarial-5).
	fs.mu.Lock()
	fs.epicVer = 0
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

func TestKanbanStaleQueryGatingEmptyColumnGapAndLocalizations(t *testing.T) {
	now := time.Date(2026, 12, 21, 14, 30, 0, 0, time.UTC)
	t.Run("stale_cursors_and_drilldown_blocked_across_filter_and_page_changes", func(t *testing.T) {
		checkKanbanStaleQueryGating(t, now)
	})
	t.Run("horizontal_navigation_crosses_empty_column_gap_across_renders", func(t *testing.T) {
		checkKanbanEmptyColumnCrossing(t, now)
	})
	t.Run("all_api_wait_reasons_unavailable_reasons_blockers_and_whitespace_paths", func(t *testing.T) {
		checkKanbanLocalizationsAndPaths(t, now)
	})
	t.Run("goal_title_header_refreshes_and_external_closure_precedence", func(t *testing.T) {
		checkKanbanGoalTitleRefreshAndClosurePrecedence(t, now)
	})
	t.Run("done_card_preserves_stage_and_surfaces_open_request_signals", func(t *testing.T) {
		checkKanbanDoneCardOpenVsClosedRequest(t, now)
	})
	t.Run("fast_A_B_A_transitions_wait_for_fresh_response_on_both_boards", func(t *testing.T) {
		checkKanbanFastABATransitionsGoals(t, now)
		checkKanbanFastABATransitionsTasks(t, now)
	})
}

func checkKanbanStaleQueryGating(t *testing.T, now time.Time) {
	t.Helper()
	s := NewState("http://127.0.0.1:7331")
	s.ApplySnapshot(OverviewSnapshot{FetchedAt: now}, nil)

	// Upstream: load page 1, press ']' twice before page 2 arrives -> second ']' is a no-op.
	s.HandleKey(Key{Code: KeyRune, Rune: 'b'}, 24)
	s.ApplyKanbanGoals(KanbanGoalsUpdate{QueryKey: s.CurrentView().KanbanGoals.queryKey(0), Report: sampleKanbanGoalsReport(now), FetchedAt: now})
	if act := s.HandleKey(Key{Code: KeyRune, Rune: ']'}, 24); act.Kind != ActionFetchDetail || act.After != "5" {
		t.Fatalf("expected page 2 fetch, got %+v", act)
	}
	if act := s.HandleKey(Key{Code: KeyRune, Rune: ']'}, 24); act.Kind != ActionNone {
		t.Fatalf("duplicate ']' before load must be blocked, got %+v", act)
	}
	if len(s.CurrentView().KanbanGoals.PageCursors) != 1 {
		t.Fatalf("duplicate ']' corrupted PageCursors: %v", s.CurrentView().KanbanGoals.PageCursors)
	}
	// Change project filter via 'f' and render before response: Enter & ']' must be blocked.
	s.HandleKey(Key{Code: KeyRune, Rune: 'f'}, 24)
	_ = RenderPlainLines(s, 120, 26, now)
	if act := s.HandleKey(Key{Code: KeyEnter}, 24); act.Kind != ActionNone {
		t.Fatalf("Enter on stale Upstream rows after filter switch must be blocked, got %+v", act)
	}
	if act := s.HandleKey(Key{Code: KeyRune, Rune: ']'}, 24); act.Kind != ActionNone {
		t.Fatalf("']' on stale Upstream cursor after filter switch must be blocked, got %+v", act)
	}
	// Failed fetch on new filter must keep Enter and ']' blocked.
	s.ApplyKanbanGoals(KanbanGoalsUpdate{QueryKey: s.CurrentView().KanbanGoals.queryKey(0), Err: ErrUnavailable})
	_ = RenderPlainLines(s, 120, 26, now)
	if act := s.HandleKey(Key{Code: KeyEnter}, 24); act.Kind != ActionNone {
		t.Fatalf("Enter after failed filter fetch must remain blocked, got %+v", act)
	}

	// Same check on Downstream.
	s.HandleKey(Key{Code: KeyEsc}, 24)
	s.HandleKey(Key{Code: KeyRune, Rune: 't'}, 24)
	s.ApplyKanbanTasks(KanbanTasksUpdate{QueryKey: s.CurrentView().KanbanTasks.queryKey(0), Report: sampleKanbanTasksReport(now), FetchedAt: now})
	s.HandleKey(Key{Code: KeyRune, Rune: 'f'}, 24)
	_ = RenderPlainLines(s, 120, 26, now)
	if act := s.HandleKey(Key{Code: KeyEnter}, 24); act.Kind != ActionNone {
		t.Fatalf("Enter on stale Downstream rows after filter switch must be blocked, got %+v", act)
	}
	if act := s.HandleKey(Key{Code: KeyRune, Rune: ']'}, 24); act.Kind != ActionNone {
		t.Fatalf("']' on stale Downstream cursor after filter switch must be blocked, got %+v", act)
	}
}

func checkKanbanEmptyColumnCrossing(t *testing.T, now time.Time) {
	t.Helper()
	s := NewState("http://127.0.0.1:7331")
	s.ApplySnapshot(OverviewSnapshot{FetchedAt: now}, nil)
	s.HandleKey(Key{Code: KeyRune, Rune: 't'}, 24)
	s.ApplyKanbanTasks(KanbanTasksUpdate{
		QueryKey: s.CurrentView().KanbanTasks.queryKey(0),
		Report: store.KanbanTasksReport{
			AsOf:     now.Format(time.RFC3339Nano),
			Projects: sampleKanbanProjects(),
			Tasks: []store.KanbanTaskItem{
				{ID: "card:wait-1", Kind: "card", ProjectID: kanbanProjA, ProjectName: "Alpha", RequestID: kanbanReq1, Title: "Wait card", BoardStage: "waiting"},
				{ID: "card:rev-1", Kind: "card", ProjectID: kanbanProjA, ProjectName: "Alpha", RequestID: kanbanReq2, Title: "Review card", BoardStage: "review"},
			},
		},
		FetchedAt: now,
	})
	// Col 0 (Waiting) -> Right -> Col 1 (empty Development) -> Render -> must stay on Col 1!
	s.HandleKey(Key{Code: KeyRight}, 24)
	_ = RenderPlainLines(s, 120, 26, now)
	if s.CurrentView().KanbanTasks.ActiveCol != 1 {
		t.Fatalf("render snapped back from empty column 1 to col %d", s.CurrentView().KanbanTasks.ActiveCol)
	}
	// Right again crosses gap to Col 2 (Review).
	s.HandleKey(Key{Code: KeyRight}, 24)
	_ = RenderPlainLines(s, 120, 26, now)
	if s.CurrentView().KanbanTasks.ActiveCol != 2 || s.CurrentView().KanbanTasks.SelectedID != "card:rev-1" {
		t.Fatalf("failed to cross empty column gap: col=%d id=%s", s.CurrentView().KanbanTasks.ActiveCol, s.CurrentView().KanbanTasks.SelectedID)
	}
}

func checkKanbanLocalizationsAndPaths(t *testing.T, now time.Time) {
	t.Helper()
	// All 9 store Downstream wait reasons must localize to Russian.
	for _, code := range []string{
		"version_suspended", "goal_unapproved", "epic_dependency", "consultation",
		"card_dependency", "owner_question", "ready_for_slot", "directed_message", "setup_retry_backoff",
	} {
		if got := kanbanWaitReasonRU(code); got == code {
			t.Fatalf("wait reason %q was not localized", code)
		}
	}
	// All 8 OpenAPI workspace-files unavailable_reason enum values must localize to Russian.
	for _, code := range []string{
		"project_archived", "request_not_active", "workspace_not_ready", "binding_changed",
		"workspace_invalid", "timeout", "output_limit_exceeded", "inspection_failed",
	} {
		if got := workspaceFilesUnavailableRU(code); got == code {
			t.Fatalf("unavailable_reason %q was not localized", code)
		}
	}
	// RequestBlocked card keeps its own WaitReason, and blocker kind uses blockerKindRU.
	cardItem := store.KanbanTaskItem{
		ID: "card:blk", Kind: "card", ProjectID: kanbanProjA, ProjectName: "Alpha",
		RequestID: kanbanReq1, Title: "Blocked req card", BoardStage: "development",
		RequestBlocked: true, WaitReason: "card_dependency",
		Blocked: &store.KanbanBlocker{Role: "developer", BlockerKind: "setup_failure"},
	}
	pLine, _ := formatTaskPrimaryLine(cardItem, now, now)
	if strings.Contains(pLine, "setup_failure") || !strings.Contains(pLine, "ошибка подготовки") {
		t.Fatalf("expected localized blocker kind via blockerKindRU, got %q", pLine)
	}
	sLine, _ := formatTaskSecondaryLine(cardItem, false)
	if !strings.Contains(sLine, "Ждёт карточки") {
		t.Fatalf("RequestBlocked suppressed independent card WaitReason: %q", sLine)
	}
	// Significant whitespace in Git paths must remain visually distinct.
	p1 := formatActivityFilePath("a b.go", "")
	p2 := formatActivityFilePath("a  b.go", "")
	p3 := formatActivityFilePath(" a.go", "")
	if p1 == p2 || p1 == p3 || p2 == p3 {
		t.Fatalf("distinct whitespace paths collapsed: p1=%q p2=%q p3=%q", p1, p2, p3)
	}
}

func checkKanbanGoalTitleRefreshAndClosurePrecedence(t *testing.T, now time.Time) {
	t.Helper()
	s := NewState("http://127.0.0.1:7331")
	s.ApplySnapshot(OverviewSnapshot{FetchedAt: now}, nil)
	s.openKanbanTasks("", kanbanGoal3, "Старое название цели", kanbanProjA)
	s.ApplyKanbanTasks(KanbanTasksUpdate{
		QueryKey: s.CurrentView().KanbanTasks.queryKey(0),
		Report: store.KanbanTasksReport{
			AsOf:     now.Format(time.RFC3339Nano),
			Projects: sampleKanbanProjects(),
			Tasks: []store.KanbanTaskItem{{
				ID: "req:" + kanbanReq1, Kind: "request", ProjectID: kanbanProjA, ProjectName: "Alpha",
				RequestID: kanbanReq1, GoalID: strPtr(kanbanGoal3), GoalTitle: strPtr("Новое название цели v2"),
				Title: "Закрытая задача", BoardStage: "closed_external", ClosedExternal: true,
				OpenQuestions: 1, Blocked: &store.KanbanBlocker{Role: "coordinator", BlockerKind: "setup_failed"},
			}},
		},
		FetchedAt: now,
	})
	if s.CurrentView().KanbanTasks.GoalTitle != "Новое название цели v2" {
		t.Fatalf("filtered Downstream header kept stale goal title: %q", s.CurrentView().KanbanTasks.GoalTitle)
	}
	plain := strings.Join(RenderPlainLines(s, 130, 26, now), "\n")
	if !strings.Contains(plain, "Новое название цели v2") || !strings.Contains(plain, "Закрыт извне") {
		t.Fatalf("expected updated goal title and Закрыт извне precedence:\n%s", plain)
	}
}

func checkKanbanDoneCardOpenVsClosedRequest(t *testing.T, now time.Time) {
	t.Helper()
	reviewDoneCard := store.KanbanTaskItem{
		ID: "card:done-rev", Kind: "card", ProjectID: kanbanProjA, ProjectName: "Alpha",
		RequestID: kanbanReq1, RequestState: "in_progress", Title: "Готовая под ревью", BoardStage: "done",
		ActiveReview: &store.OverviewReview{ID: "rev-2", Round: 2, Profile: "hybrid", State: domain.RequestReviewRunning},
	}
	queuedDoneCard := store.KanbanTaskItem{
		ID: "card:done-q", Kind: "card", ProjectID: kanbanProjA, ProjectName: "Alpha",
		RequestID: kanbanReq2, RequestState: "in_progress", Title: "Готовая с сообщением", BoardStage: "done",
		Queued: &store.KanbanQueued{Participant: kanbanCard2, Role: "developer", QueueReason: "directed_message"},
	}
	blockedReqDoneCard := store.KanbanTaskItem{
		ID: "card:done-blk", Kind: "card", ProjectID: kanbanProjA, ProjectName: "Alpha",
		RequestID: kanbanReq3, RequestState: "in_progress", Title: "Готовая в блок-запросе", BoardStage: "done",
		RequestBlocked: true, RequestBlocker: &store.KanbanBlocker{Role: "coordinator", BlockerKind: "setup_failure"},
	}
	closedDoneCard := store.KanbanTaskItem{
		ID: "card:done-closed", Kind: "card", ProjectID: kanbanProjA, ProjectName: "Alpha",
		RequestID: kanbanReq4, RequestState: "done", Title: "Закрытая готовая", BoardStage: "done",
	}

	// All four cards stay in the Готово column (index 5).
	cols := buildTaskColumns([]store.KanbanTaskItem{reviewDoneCard, queuedDoneCard, blockedReqDoneCard, closedDoneCard})
	if len(cols[5].items) != 4 {
		t.Fatalf("expected all 4 done cards in Готово column, got %d", len(cols[5].items))
	}

	// Open-request done cards surface active review / queued / request blocker in both primary line and color.
	if st := taskTitleStyle(reviewDoneCard); st != ansiCyan {
		t.Fatalf("expected ansiCyan for done card under active review, got %q", st)
	}
	if line, _ := formatTaskPrimaryLine(reviewDoneCard, now, now); !strings.Contains(line, "Ревью r2: идёт") {
		t.Fatalf("done card under active review lost review indicator: %q", line)
	}
	if st := taskTitleStyle(queuedDoneCard); st != ansiYellow {
		t.Fatalf("expected ansiYellow for done card with queued directed message, got %q", st)
	}
	if line, _ := formatTaskPrimaryLine(queuedDoneCard, now, now); !strings.Contains(line, "Очередь (Разраб.) · сообщение") {
		t.Fatalf("done card with queued directed message lost queue indicator: %q", line)
	}
	if st := taskTitleStyle(blockedReqDoneCard); st != ansiBoldRed {
		t.Fatalf("expected ansiBoldRed for done card on blocked open request, got %q", st)
	}
	if st := taskTitleStyle(closedDoneCard); st != ansiDim {
		t.Fatalf("expected ansiDim for closed done request card, got %q", st)
	}
	if line, _ := formatTaskPrimaryLine(closedDoneCard, now, now); line != "Готово" {
		t.Fatalf("expected Готово for closed done request card, got %q", line)
	}

	// Selection preview distinguishes card stage ("Готово") from request state ("в работе" vs "завершён").
	s := NewState("http://127.0.0.1:7331")
	s.ApplySnapshot(OverviewSnapshot{FetchedAt: now}, nil)
	s.openKanbanTasks("", "", "", "")
	s.ApplyKanbanTasks(KanbanTasksUpdate{
		QueryKey:  s.CurrentView().KanbanTasks.queryKey(0),
		Report:    store.KanbanTasksReport{AsOf: now.Format(time.RFC3339Nano), Projects: sampleKanbanProjects(), Tasks: []store.KanbanTaskItem{reviewDoneCard, blockedReqDoneCard, closedDoneCard}},
		FetchedAt: now,
	})
	openPrev := strings.Join(RenderPlainLines(s, 130, 26, now), "\n")
	if !strings.Contains(openPrev, "Готово · [Alpha] · запрос "+ShortID(kanbanReq1)+" (в работе)") || !strings.Contains(openPrev, "ревью r2") {
		t.Fatalf("preview failed to distinguish done card from open request under review:\n%s", openPrev)
	}
	s.HandleKey(Key{Code: KeyDown}, 26)
	blkPrev := strings.Join(RenderPlainLines(s, 130, 26, now), "\n")
	if !strings.Contains(blkPrev, "блок запроса") {
		t.Fatalf("preview missing request blocker on done card:\n%s", blkPrev)
	}
	s.HandleKey(Key{Code: KeyDown}, 26)
	closedPrev := strings.Join(RenderPlainLines(s, 130, 26, now), "\n")
	if !strings.Contains(closedPrev, "Готово · [Alpha] · запрос "+ShortID(kanbanReq4)+" (завершён)") {
		t.Fatalf("preview missing closed request state on done card:\n%s", closedPrev)
	}
}

func checkKanbanFastABATransitionsGoals(t *testing.T, now time.Time) {
	t.Helper()
	s := NewState("http://127.0.0.1:7331")
	s.ApplySnapshot(OverviewSnapshot{FetchedAt: now}, nil)
	s.HandleKey(Key{Code: KeyRune, Rune: 'b'}, 24)
	repA := sampleKanbanGoalsReport(now)
	keyA := s.CurrentView().KanbanGoals.queryKey(0)
	s.ApplyKanbanGoals(KanbanGoalsUpdate{QueryKey: keyA, Report: repA, FetchedAt: now})

	// Fast A -> B (']') -> A ('[') before B responds.
	s.HandleKey(Key{Code: KeyRune, Rune: ']'}, 24)
	backAct := s.HandleKey(Key{Code: KeyRune, Rune: '['}, 24)
	if backAct.Kind != ActionFetchDetail || backAct.After != "" {
		t.Fatalf("expected '[' to refetch page 1 A, got %+v", backAct)
	}
	if s.CurrentView().KanbanGoals.queryMatchesLoaded(0) {
		t.Fatal("goals A->B->A falsely treated cached A with cleared pagination as loaded")
	}
	loadingText := strings.Join(RenderPlainLines(s, 120, 26, now), "\n")
	if !strings.Contains(loadingText, "Загрузка целей") {
		t.Fatalf("expected loading screen after A->B->A, got:\n%s", loadingText)
	}
	if act := s.HandleKey(Key{Code: KeyRune, Rune: ']'}, 24); act.Kind != ActionNone {
		t.Fatalf("']' must stay blocked while A refetches, got %+v", act)
	}
	if act := s.HandleKey(Key{Code: KeyEnter}, 24); act.Kind != ActionNone {
		t.Fatalf("Enter must stay blocked while A refetches, got %+v", act)
	}
	// Refetch failure for A must show LoadError (not stale rows without '+').
	s.ApplyKanbanGoals(KanbanGoalsUpdate{QueryKey: keyA, Err: ErrUnavailable})
	errText := strings.Join(RenderPlainLines(s, 120, 26, now), "\n")
	if !strings.Contains(errText, "Ошибка:") || s.CurrentView().KanbanGoals.queryMatchesLoaded(0) {
		t.Fatalf("failed A refetch preserved stale rows:\n%s", errText)
	}
	// Fresh A response restores truncation and ']'.
	s.ApplyKanbanGoals(KanbanGoalsUpdate{QueryKey: keyA, Report: repA, FetchedAt: now})
	if !s.CurrentView().KanbanGoals.Truncated || s.CurrentView().KanbanGoals.NextAfter != "5" {
		t.Fatal("fresh A response did not restore pagination metadata")
	}
	// Fast filter cycle All -> Alpha -> Beta -> All before any response arrives.
	s.HandleKey(Key{Code: KeyRune, Rune: 'f'}, 24)
	s.HandleKey(Key{Code: KeyRune, Rune: 'f'}, 24)
	s.HandleKey(Key{Code: KeyRune, Rune: 'f'}, 24)
	if s.CurrentView().KanbanGoals.ProjectID != "" || s.CurrentView().KanbanGoals.queryMatchesLoaded(0) {
		t.Fatal("goals filter A->B->C->A falsely accepted cached A without refetch")
	}
}

func checkKanbanFastABATransitionsTasks(t *testing.T, now time.Time) {
	t.Helper()
	s := NewState("http://127.0.0.1:7331")
	s.ApplySnapshot(OverviewSnapshot{FetchedAt: now}, nil)
	s.HandleKey(Key{Code: KeyRune, Rune: 't'}, 24)
	repA := sampleKanbanTasksReport(now)
	keyA := s.CurrentView().KanbanTasks.queryKey(0)
	s.ApplyKanbanTasks(KanbanTasksUpdate{QueryKey: keyA, Report: repA, FetchedAt: now})

	// Fast A -> B (']') -> A ('[') before B responds.
	s.HandleKey(Key{Code: KeyRune, Rune: ']'}, 24)
	backAct := s.HandleKey(Key{Code: KeyRune, Rune: '['}, 24)
	if backAct.Kind != ActionFetchDetail || backAct.After != "" {
		t.Fatalf("expected '[' to refetch tasks page 1 A, got %+v", backAct)
	}
	if s.CurrentView().KanbanTasks.queryMatchesLoaded(0) {
		t.Fatal("tasks A->B->A falsely treated cached A with cleared pagination as loaded")
	}
	if act := s.HandleKey(Key{Code: KeyEnter}, 24); act.Kind != ActionNone {
		t.Fatalf("Enter must stay blocked while tasks A refetches, got %+v", act)
	}
	if act := s.HandleKey(Key{Code: KeyRune, Rune: ']'}, 24); act.Kind != ActionNone {
		t.Fatalf("']' must stay blocked while tasks A refetches, got %+v", act)
	}
	// Failed refetch of A shows error and blocks navigation/drilldown.
	s.ApplyKanbanTasks(KanbanTasksUpdate{QueryKey: keyA, Err: ErrUnavailable})
	if s.CurrentView().KanbanTasks.queryMatchesLoaded(0) || s.CurrentView().KanbanTasks.LoadError == "" {
		t.Fatal("failed tasks A refetch did not enter error state")
	}
	// Fresh refetch of A restores cursor and navigation.
	s.ApplyKanbanTasks(KanbanTasksUpdate{QueryKey: keyA, Report: repA, FetchedAt: now})
	if !s.CurrentView().KanbanTasks.Truncated || s.CurrentView().KanbanTasks.NextAfter != "2:10:0" {
		t.Fatal("fresh tasks A response did not restore pagination metadata")
	}
	// Fast filter cycle All -> Alpha -> Beta -> All before responses arrive.
	s.HandleKey(Key{Code: KeyRune, Rune: 'f'}, 24)
	s.HandleKey(Key{Code: KeyRune, Rune: 'f'}, 24)
	s.HandleKey(Key{Code: KeyRune, Rune: 'f'}, 24)
	if s.CurrentView().KanbanTasks.ProjectID != "" || s.CurrentView().KanbanTasks.queryMatchesLoaded(0) {
		t.Fatal("tasks filter A->B->C->A falsely accepted cached A without refetch")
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
