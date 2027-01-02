package tui

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"slices"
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
				ID:           "req:" + kanbanReq6,
				Kind:         "request",
				ProjectID:    kanbanProjA,
				ProjectName:  "Alpha",
				RequestID:    kanbanReq6,
				RequestGoal:  "Связка API канбана",
				RequestState: "todo",
				Title:        "Связка API канбана",
				BoardStage:   "waiting",
				WaitReason:   "ready_for_slot",
				Queued: &store.KanbanQueued{
					Participant: domain.Coordinator,
					Role:        domain.Coordinator,
					QueueReason: "ready_for_slot",
				},
			},
			{
				ID:            "card:" + kanbanCard1,
				Kind:          "card",
				ProjectID:     kanbanProjA,
				ProjectName:   "Alpha",
				RequestID:     kanbanReq1,
				RequestGoal:   "Живые колонки",
				RequestState:  "in_progress",
				CardID:        strPtr(kanbanCard1),
				CardTitle:     strPtr("Живые колонки TUI"),
				CardStage:     strPtr("development"),
				CardVersion:   2,
				Title:         "Живые колонки TUI",
				BoardStage:    "development",
				OpenQuestions: 1,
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
				RequestGoal:    "Миграция v35",
				RequestState:   domain.RequestClosedExternal,
				CardID:         strPtr(kanbanCard6),
				Title:          "Миграция v35",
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

	// Both 'b' and 't' open ViewKanbanTasks directly from Overview.
	act := s.HandleKey(Key{Code: KeyRune, Rune: 'b'}, 24)
	if act.Kind != ActionFetchDetail || act.View != ViewKanbanTasks {
		t.Fatalf("expected ActionFetchDetail ViewKanbanTasks on 'b', got %+v", act)
	}
	s.ApplyKanbanTasks(KanbanTasksUpdate{QueryKey: s.CurrentView().KanbanTasks.queryKey(0), Report: sampleKanbanTasksReport(now), FetchedAt: now})

	drillTasksPage2ToReportAndBack(t, s, now)
	verifyTasksFiltersAndBackToMain(t, s)
}

func drillTasksPage2ToReportAndBack(t *testing.T, s *State, now time.Time) {
	t.Helper()
	act := s.HandleKey(Key{Code: KeyRune, Rune: ']'}, 24)
	if act.Kind != ActionFetchDetail || act.After != "2:10:0" {
		t.Fatalf("expected page 2 fetch with cursor 2:10:0, got %+v", act)
	}
	// Late page 1 response must be ignored!
	s.ApplyKanbanTasks(KanbanTasksUpdate{
		QueryKey:  fmt.Sprintf("tasks|%s||%d", "", store.DefaultKanbanTasksLimit),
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

	// Open Request details -> Report -> Esc -> Esc back to Kanban page 2.
	verifyTasksPage2DetailRoundTrip(t, s)
}

func verifyTasksPage2DetailRoundTrip(t *testing.T, s *State) {
	t.Helper()
	if act := s.HandleKey(Key{Code: KeyEnter}, 24); act.Kind != ActionFetchDetail || act.View != ViewRequest || act.RequestID != kanbanReq3 {
		t.Fatalf("expected ViewRequest for %s, got %+v", kanbanReq3, act)
	}
	backAct := s.HandleKey(Key{Code: KeyEsc}, 24)
	if backAct.Kind != ActionFetchDetail || backAct.View != ViewKanbanTasks || backAct.After != "2:10:0" {
		t.Fatalf("Esc did not restore page 2 query: %+v", backAct)
	}
	kt := s.CurrentView().KanbanTasks
	if kt.SelectedID != "card:p2-c" || kt.ActiveCol != 1 || kt.ColScroll[1] != 1 || kt.pageNumber() != 2 {
		t.Fatalf("Esc lost Kanban tasks state: id=%s col=%d scroll=%v page=%d", kt.SelectedID, kt.ActiveCol, kt.ColScroll, kt.pageNumber())
	}
}

func verifyTasksFiltersAndBackToMain(t *testing.T, s *State) {
	t.Helper()
	if prevAct := s.HandleKey(Key{Code: KeyRune, Rune: '['}, 24); prevAct.Kind != ActionFetchDetail || prevAct.After != "" || s.CurrentView().KanbanTasks.pageNumber() != 1 {
		t.Fatalf("expected previous page 1 fetch, got %+v", prevAct)
	}
	if filtAct := s.HandleKey(Key{Code: KeyRune, Rune: 'f'}, 24); filtAct.Kind != ActionFetchDetail || filtAct.ProjectID != kanbanProjA {
		t.Fatalf("expected 'f' to filter project Alpha, got %+v", filtAct)
	}
	s.HandleKey(Key{Code: KeyEsc}, 24)
	if s.CurrentView().Kind != ViewMain {
		t.Fatalf("expected Esc back to ViewMain, got %s", s.CurrentView().Kind)
	}
}

func TestKanbanPhaseChangeFollowsSelectionAndMarksUnknownStage(t *testing.T) {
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
	s.ApplyKanbanTasks(KanbanTasksUpdate{QueryKey: s.CurrentView().KanbanTasks.queryKey(0), Err: ErrUnavailable})
	errFrame := strings.Join(RenderPlainLines(s, 100, 24, now), "\n")
	if !strings.Contains(errFrame, "Esc") || !strings.Contains(errFrame, "Не удалось загрузить") {
		t.Fatalf("expected clear error banner with Esc hint:\n%s", errFrame)
	}
	s.HandleKey(Key{Code: KeyEsc}, 24)
	if s.CurrentView().Kind != ViewMain {
		t.Fatalf("board failure blocked returning to overview")
	}

	// Empty tasks page must still allow ←/→, f, and Esc safely.
	s.HandleKey(Key{Code: KeyRune, Rune: 't'}, 24)
	s.ApplyKanbanTasks(KanbanTasksUpdate{
		QueryKey:  s.CurrentView().KanbanTasks.queryKey(0),
		Report:    store.KanbanTasksReport{AsOf: now.Format(time.RFC3339Nano), Projects: []store.KanbanProject{}, Tasks: []store.KanbanTaskItem{}},
		FetchedAt: now,
	})
	s.HandleKey(Key{Code: KeyRight}, 24)
	s.HandleKey(Key{Code: KeyEnter}, 24) // safe no-op on empty board
	emptyFrame := strings.Join(RenderPlainLines(s, 60, 24, now), "\n")
	if !strings.Contains(emptyFrame, "Задач по выбранному фильтру нет") {
		t.Fatalf("expected empty tasks guidance:\n%s", emptyFrame)
	}

	// Secret and ANSI escape sequences in task titles must be scrubbed.
	rep := store.KanbanTasksReport{
		AsOf:     now.Format(time.RFC3339Nano),
		Projects: sampleKanbanProjects(),
		Tasks: []store.KanbanTaskItem{{
			ID: "req:" + kanbanReq1, Kind: "request", ProjectID: kanbanProjA, ProjectName: "Alpha",
			RequestID: kanbanReq1, RequestGoal: "Утечка " + secret + " \x1b]0;BAD\x07",
			Title: "Утечка " + secret + " \x1b]0;BAD\x07", BoardStage: "waiting",
		}},
	}
	s.ApplyKanbanTasks(KanbanTasksUpdate{QueryKey: s.CurrentView().KanbanTasks.queryKey(0), Report: rep, FetchedAt: now})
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

	// 1. Kanban tasks wide (130x30) and narrow (60x26)
	s.HandleKey(Key{Code: KeyRune, Rune: 'b'}, 30)
	s.ApplyKanbanTasks(KanbanTasksUpdate{QueryKey: s.CurrentView().KanbanTasks.queryKey(0), Report: sampleKanbanTasksReport(fetched), FetchedAt: fetched})
	s.HandleKey(Key{Code: KeyRight}, 30) // select Разработка (card 1)
	downWide := RenderPlainLines(s, 130, 30, now)
	downWideText := strings.Join(downWide, "\n")
	for _, want := range []string{"КАНБАН ЗАДАЧ", "Ожидание (1)", "[Разработка (2)]", "Ревью (1)", "Проверка (1)", "Поставка (1)", "Готово (1)", "Живые колонки TUI", "Разраб.", "Правка"} {
		if !strings.Contains(downWideText, want) {
			t.Fatalf("wide Kanban missing %q:\n%s", want, downWideText)
		}
	}

	downNarrow := RenderPlainLines(s, 60, 26, now)
	downNarrowText := strings.Join(downNarrow, "\n")
	for _, want := range []string{"◀ Ожидание (1) │ [Разработка (2)] │ Ревью (1) ▶", "Живые колонки TUI", "Узкий экран"} {
		if !strings.Contains(downNarrowText, want) {
			t.Fatalf("narrow Kanban missing %q:\n%s", want, downNarrowText)
		}
	}
	for i, line := range downNarrow {
		if DisplayWidth(line) > 60 {
			t.Fatalf("narrow line %d exceeded 60 cols (%d): %q", i, DisplayWidth(line), line)
		}
	}

	// 2. Request details with active changed files snapshot (wide 110x32)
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
		fmt.Printf("=== 1. Kanban Tasks (130x30) ===\n%s\n\n", strings.Join(downWide, "\n"))
		fmt.Printf("=== 2. Kanban Tasks Narrow Single-Column (60x26) ===\n%s\n\n", strings.Join(downNarrow, "\n"))
		fmt.Printf("=== 3. Request Details with Live Workspace Files (110x32) ===\n%s\n", strings.Join(reqDetail, "\n"))
	}
}

type filesTestServer struct {
	t            *testing.T
	mu           sync.Mutex
	now          time.Time
	filesMode    string
	reqState     string
	cardVer      int64
	wsBranch     string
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
	st, cv, wsBranch, mode := f.reqState, f.cardVer, f.wsBranch, f.filesMode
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
		if wsBranch != "" {
			req.Workspace = &domain.RequestWorkspace{Branch: wsBranch, BaseRevision: strings.Repeat("1", 40), State: "ready"}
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
		wsBranch:  "artel/req-v1",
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
	// FilesRefreshInterval must not trigger extra /files requests.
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

	// Workspace binding change without overview fingerprint change must invalidate
	// stale files via fresh GetRequest.
	fs.mu.Lock()
	fs.wsBranch = "artel/req-v2"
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
	t.Run("external_closure_precedence", func(t *testing.T) {
		checkKanbanExternalClosurePrecedence(t, now)
	})
	t.Run("done_card_preserves_stage_and_surfaces_open_request_signals", func(t *testing.T) {
		checkKanbanDoneCardOpenVsClosedRequest(t, now)
	})
	t.Run("fast_A_B_A_transitions_wait_for_fresh_response", func(t *testing.T) {
		checkKanbanFastABATransitionsTasks(t, now)
	})
}

func checkKanbanStaleQueryGating(t *testing.T, now time.Time) {
	t.Helper()
	s := NewState("http://127.0.0.1:7331")
	s.ApplySnapshot(OverviewSnapshot{FetchedAt: now}, nil)

	s.HandleKey(Key{Code: KeyRune, Rune: 't'}, 24)
	s.ApplyKanbanTasks(KanbanTasksUpdate{QueryKey: s.CurrentView().KanbanTasks.queryKey(0), Report: sampleKanbanTasksReport(now), FetchedAt: now})
	if act := s.HandleKey(Key{Code: KeyRune, Rune: ']'}, 24); act.Kind != ActionFetchDetail || act.After != "2:10:0" {
		t.Fatalf("expected page 2 fetch, got %+v", act)
	}
	if act := s.HandleKey(Key{Code: KeyRune, Rune: ']'}, 24); act.Kind != ActionNone {
		t.Fatalf("duplicate ']' before load must be blocked, got %+v", act)
	}
	if len(s.CurrentView().KanbanTasks.PageCursors) != 1 {
		t.Fatalf("duplicate ']' corrupted PageCursors: %v", s.CurrentView().KanbanTasks.PageCursors)
	}
	s.HandleKey(Key{Code: KeyRune, Rune: 'f'}, 24)
	_ = RenderPlainLines(s, 120, 26, now)
	if act := s.HandleKey(Key{Code: KeyEnter}, 24); act.Kind != ActionNone {
		t.Fatalf("Enter on stale rows after filter switch must be blocked, got %+v", act)
	}
	if act := s.HandleKey(Key{Code: KeyRune, Rune: ']'}, 24); act.Kind != ActionNone {
		t.Fatalf("']' on stale cursor after filter switch must be blocked, got %+v", act)
	}
	s.ApplyKanbanTasks(KanbanTasksUpdate{QueryKey: s.CurrentView().KanbanTasks.queryKey(0), Err: ErrUnavailable})
	_ = RenderPlainLines(s, 120, 26, now)
	if act := s.HandleKey(Key{Code: KeyEnter}, 24); act.Kind != ActionNone {
		t.Fatalf("Enter after failed filter fetch must remain blocked, got %+v", act)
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
	// All 6 active store Kanban wait reasons must localize to Russian.
	for _, code := range []string{
		"consultation", "card_dependency", "owner_question",
		"ready_for_slot", "directed_message", "setup_retry_backoff",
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

func checkKanbanExternalClosurePrecedence(t *testing.T, now time.Time) {
	t.Helper()
	s := NewState("http://127.0.0.1:7331")
	s.ApplySnapshot(OverviewSnapshot{FetchedAt: now}, nil)
	s.openKanbanTasks("")
	s.ApplyKanbanTasks(KanbanTasksUpdate{
		QueryKey: s.CurrentView().KanbanTasks.queryKey(0),
		Report: store.KanbanTasksReport{
			AsOf:     now.Format(time.RFC3339Nano),
			Projects: sampleKanbanProjects(),
			Tasks: []store.KanbanTaskItem{{
				ID: "req:" + kanbanReq1, Kind: "request", ProjectID: kanbanProjA, ProjectName: "Alpha",
				RequestID: kanbanReq1, RequestGoal: "Закрытая задача",
				Title: "Закрытая задача", BoardStage: "closed_external", ClosedExternal: true,
				OpenQuestions: 1, Blocked: &store.KanbanBlocker{Role: "coordinator", BlockerKind: "setup_failed"},
			}},
		},
		FetchedAt: now,
	})
	plain := strings.Join(RenderPlainLines(s, 130, 26, now), "\n")
	if !strings.Contains(plain, "Закрыт извне") {
		t.Fatalf("expected Закрыт извне precedence:\n%s", plain)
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

	// All four cards stay in the Готово column (index 4 when empty Поставка is hidden).
	cols := buildTaskColumns([]store.KanbanTaskItem{reviewDoneCard, queuedDoneCard, blockedReqDoneCard, closedDoneCard})
	if len(cols) != 5 || cols[4].id != "done" || len(cols[4].items) != 4 {
		t.Fatalf("expected 5 columns with all 4 done cards in Готово (index 4), got len=%d cols=%+v", len(cols), cols)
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
	s.openKanbanTasks("")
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
	loadingText := strings.Join(RenderPlainLines(s, 120, 26, now), "\n")
	if !strings.Contains(loadingText, "Загрузка задач") {
		t.Fatalf("expected loading screen after A->B->A, got:\n%s", loadingText)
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

// TestKanbanReviewFlowWideNarrowLegacyAndUnknownProtocol verifies Kanban TUI
// rendering for review_flow_v1 (card review status, round, responsible role vs
// observed activity, dependency wait, distinct card SHA vs integrated revmux
// SHA), legacy request rendering, closed_external, and unknown protocol
// fail-closed across both wide (140x32) and narrow (64x24) viewports.
func TestKanbanReviewFlowWideNarrowLegacyAndUnknownProtocol(t *testing.T) {
	now := time.Date(2026, 12, 24, 15, 0, 0, 0, time.UTC)
	cardSHA := "1111111122222222333333334444444455555555"
	revSHA := "aaaaaaaabbbbbbbbccccccccddddddddeeeeeeee"

	reworkCard := store.KanbanTaskItem{
		ID: "card:rf-rework", Kind: "card", ProjectID: kanbanProjA, ProjectName: "Alpha",
		RequestID: kanbanReq1, RequestGoal: "Review flow goal", RequestState: "in_progress",
		ProtocolVersion: domain.RequestProtocolReviewFlow,
		CardID:          strPtr(kanbanCard1), CardStage: strPtr("review"), CardVersion: 4,
		CardReviewStatus: domain.CardReviewStatusReworkRequested, CardReviewRound: 2,
		ResponsibleRole: "developer", ResponsibleActor: kanbanCard1,
		Title: "Карточка исправления", BoardStage: "review", StageDetail: "review",
		WaitReason: "card_dependency",
		CardDependencies: []store.KanbanCardDependency{
			{CardID: kanbanCard2, CardStage: "review", CardReviewStatus: domain.CardReviewStatusPendingReview, Satisfied: false},
		},
	}
	acceptedCard := store.KanbanTaskItem{
		ID: "card:rf-accepted", Kind: "card", ProjectID: kanbanProjA, ProjectName: "Alpha",
		RequestID: kanbanReq1, RequestGoal: "Review flow goal", RequestState: "in_progress",
		ProtocolVersion: domain.RequestProtocolReviewFlow,
		CardID:          strPtr(kanbanCard2), CardStage: strPtr("review"), CardVersion: 5,
		CardReviewStatus: domain.CardReviewStatusAccepted, CardReviewRound: 2, CardRevision: cardSHA,
		ResponsibleRole: domain.Coordinator, ResponsibleActor: domain.Coordinator,
		Title: "Карточка принята", BoardStage: "review", StageDetail: "review",
		ActiveReview: &store.OverviewReview{
			ID: "99999999-9999-4999-8999-999999999999", Round: 3, Profile: "hybrid-final",
			State: domain.RequestReviewRunning, Revision: revSHA, CreatedAt: now.Format(time.RFC3339Nano),
		},
	}
	reverifyCard := store.KanbanTaskItem{
		ID: "card:rf-reverify", Kind: "card", ProjectID: kanbanProjA, ProjectName: "Alpha",
		RequestID: kanbanReq1, RequestGoal: "Review flow goal", RequestState: "in_progress",
		ProtocolVersion: domain.RequestProtocolReviewFlow,
		CardID:          strPtr("cccccccc-cccc-4ccc-8ccc-cccccccccccc"), CardStage: strPtr("review"), CardVersion: 5,
		CardReviewStatus: domain.CardReviewStatusReverifyRequired, CardReviewRound: 1, CardRevision: cardSHA,
		ResponsibleRole: domain.Coordinator, ResponsibleActor: domain.Coordinator,
		Title: "Карточка перепроверки", BoardStage: "review", StageDetail: "review",
		WaitReason: "reverify_required",
	}
	legacyCard := store.KanbanTaskItem{
		ID: "card:legacy", Kind: "card", ProjectID: kanbanProjA, ProjectName: "Alpha",
		RequestID: kanbanReq2, RequestGoal: "Старый запрос", RequestState: "in_progress",
		CardID: strPtr("dddddddd-dddd-4ddd-8ddd-dddddddddddd"), CardStage: strPtr("review"), CardVersion: 3,
		ResponsibleRole: domain.Coordinator, ResponsibleActor: domain.Coordinator,
		Title: "Наследие", BoardStage: "review", StageDetail: "review",
	}
	unknownProtoCard := store.KanbanTaskItem{
		ID: "card:unknown-proto", Kind: "card", ProjectID: kanbanProjA, ProjectName: "Alpha",
		RequestID: kanbanReq3, RequestGoal: "Будущий запрос", RequestState: "done",
		ProtocolVersion: "review_flow_v99", UnknownProtocol: true,
		CardID: strPtr("eeeeeeee-eeee-4eee-8eee-eeeeeeeeeeee"), CardStage: strPtr("done"), CardVersion: 2,
		Title: "Неизв. протокол", BoardStage: "done", StageDetail: "done",
		WaitReason: "unsupported_protocol",
	}

	// Assignment alone must NOT look like observed activity; unknown protocol must NEVER look like success.
	if p, _ := formatTaskPrimaryLine(reworkCard, now, now); !strings.Contains(p, "Исправление r2 (Разраб.)") {
		t.Fatalf("unexpected rework primary line: %q", p)
	}
	if p, _ := formatTaskPrimaryLine(reverifyCard, now, now); !strings.Contains(p, "Перепроверка r1 (Коорд.)") {
		t.Fatalf("unexpected reverify primary line: %q", p)
	}
	if p, _ := formatTaskPrimaryLine(unknownProtoCard, now, now); p != "Неподдерж. протокол" {
		t.Fatalf("unknown protocol must fail closed, got %q", p)
	}
	if p, _ := formatTaskPrimaryLine(legacyCard, now, now); p != "Ревью" {
		t.Fatalf("legacy card primary line changed unexpectedly: %q", p)
	}

	// Preview distinguishes card SHA vs integrated revmux SHA and separates responsible role from activity.
	prevAccepted := strings.Join(formatTaskPreviewDetails(acceptedCard, now, now, ""), " · ")
	for _, want := range []string{
		"карт.: промежуточно принята (r2)",
		"отв.: коорд",
		"SHA карт.: " + ShortID(cardSHA),
		"общее ревью r3 (выполняется), SHA пров.: " + ShortID(revSHA),
	} {
		if !strings.Contains(prevAccepted, want) {
			t.Fatalf("accepted card preview missing %q in %q", want, prevAccepted)
		}
	}
	if strings.Contains(prevAccepted, "Готово") {
		t.Fatalf("intermediate accepted card must not render as Готово: %q", prevAccepted)
	}
	prevRework := strings.Join(formatTaskPreviewDetails(reworkCard, now, now, ""), " · ")
	for _, want := range []string{"карт.: исправление (r2)", "отв.: разраб", "ожидание: Ждёт карточки"} {
		if !strings.Contains(prevRework, want) {
			t.Fatalf("rework preview missing %q in %q", want, prevRework)
		}
	}
	for _, forbid := range []string{"Правка", "Запуск", "Чтен.", "ход "} {
		if strings.Contains(prevRework, forbid) {
			t.Fatalf("responsible assignment must not be shown as observed activity (%q): %q", forbid, prevRework)
		}
	}
	prevUnk := strings.Join(formatTaskPreviewDetails(unknownProtoCard, now, now, ""), " · ")
	if !strings.Contains(prevUnk, "неподдерживаемый протокол (review_flow_v99)") {
		t.Fatalf("unknown protocol preview missing warning: %q", prevUnk)
	}

	// Wide (140x32) and narrow (64x24) renders with a 140-char goal must never
	// clip the review round, responsible role, card SHA, or integrated review SHA.
	longGoalCard := acceptedCard
	longGoalCard.RequestGoal = strings.Repeat("G", 140)
	tasks := []store.KanbanTaskItem{reworkCard, longGoalCard, reverifyCard, legacyCard, unknownProtoCard}
	for _, tc := range []struct {
		name string
		w, h int
	}{
		{"wide", 140, 32},
		{"narrow", 64, 24},
	} {
		s := NewState("http://127.0.0.1:7331")
		s.ApplySnapshot(OverviewSnapshot{FetchedAt: now}, nil)
		s.openKanbanTasks("")
		s.ApplyKanbanTasks(KanbanTasksUpdate{
			QueryKey:  s.CurrentView().KanbanTasks.queryKey(0),
			Report:    store.KanbanTasksReport{AsOf: now.Format(time.RFC3339Nano), Projects: sampleKanbanProjects(), Tasks: tasks},
			FetchedAt: now,
		})
		s.CurrentView().KanbanTasks.SelectedID = longGoalCard.ID
		s.CurrentView().KanbanTasks.reconcileSelection()
		lines := RenderPlainLines(s, tc.w, tc.h, now)
		for i, ln := range lines {
			if DisplayWidth(ln) > tc.w {
				t.Fatalf("%s line %d exceeded width %d: %q", tc.name, i, tc.w, ln)
			}
		}
		frame := strings.Join(lines, "\n")
		for _, want := range []string{
			"Карточка принята",
			"карт.: промежуточно принята (r2)",
			"отв.: коорд",
			"SHA карт.: " + ShortID(cardSHA),
			"общее ревью r3 (выполняется), SHA пров.: " + ShortID(revSHA),
		} {
			if !strings.Contains(frame, want) {
				t.Fatalf("%s rendered frame missing %q:\n%s", tc.name, want, frame)
			}
		}
	}
}

func assertKanbanColState(t *testing.T, label string, kt *KanbanTasksState, wantCol int, wantID, wantSel string) {
	t.Helper()
	if kt.ActiveCol != wantCol || kt.ActiveColID != wantID || kt.SelectedID != wantSel {
		t.Fatalf("%s: got col=%d id=%q sel=%q, want col=%d id=%q sel=%q", label, kt.ActiveCol, kt.ActiveColID, kt.SelectedID, wantCol, wantID, wantSel)
	}
}

func TestKanbanDynamicDeliveryColumnPreservesSelectionAndScroll(t *testing.T) {
	now := time.Date(2026, 12, 28, 19, 0, 0, 0, time.UTC)
	done1 := store.KanbanTaskItem{ID: "card:done1", Kind: "card", ProjectID: kanbanProjA, ProjectName: "Alpha", RequestID: kanbanReq1, RequestState: "done", Title: "Готовая 1", BoardStage: "done"}
	done2 := store.KanbanTaskItem{ID: "card:done2", Kind: "card", ProjectID: kanbanProjA, ProjectName: "Alpha", RequestID: kanbanReq2, RequestState: "done", Title: "Готовая 2", BoardStage: "done"}
	done3 := store.KanbanTaskItem{ID: "card:done3", Kind: "card", ProjectID: kanbanProjA, ProjectName: "Alpha", RequestID: kanbanReq3, RequestState: "done", Title: "Готовая 3", BoardStage: "done"}
	deliv1 := store.KanbanTaskItem{ID: "card:deliv1", Kind: "card", ProjectID: kanbanProjA, ProjectName: "Alpha", RequestID: kanbanReq4, RequestState: "in_progress", Title: "PR #1", BoardStage: "delivery", StageDetail: "pull_request"}
	unk1 := store.KanbanTaskItem{ID: "card:unk1", Kind: "card", ProjectID: kanbanProjA, ProjectName: "Alpha", RequestID: kanbanReq5, RequestState: "in_progress", Title: "Неизв", BoardStage: "weird", UnknownStage: true}

	s := NewState("http://127.0.0.1:7331")
	s.ApplySnapshot(OverviewSnapshot{FetchedAt: now}, nil)
	s.openKanbanTasks("")
	kt := s.CurrentView().KanbanTasks
	applyTasks := func(ts time.Time, tasks ...store.KanbanTaskItem) {
		s.ApplyKanbanTasks(KanbanTasksUpdate{
			QueryKey:  kt.queryKey(0),
			Report:    store.KanbanTasksReport{AsOf: ts.Format(time.RFC3339Nano), Projects: sampleKanbanProjects(), Tasks: tasks},
			FetchedAt: ts,
		})
	}

	// Start with no delivery tasks: 5 columns, Поставка hidden.
	applyTasks(now, done1, done2, done3)
	if plain5 := strings.Join(RenderPlainLines(s, 130, 18, now), "\n"); strings.Contains(plain5, "Поставка") {
		t.Fatalf("empty Поставка column must be hidden:\n%s", plain5)
	}
	// Move down inside Готово (index 4) so scroll > 0 on small height.
	s.HandleKey(Key{Code: KeyDown}, 18)
	s.HandleKey(Key{Code: KeyDown}, 18)
	_ = RenderPlainLines(s, 130, 18, now)
	assertKanbanColState(t, "initial done", kt, 4, "done", done3.ID)
	if kt.ColScroll[4] == 0 {
		t.Fatalf("expected non-zero scroll in Готово, got %v", kt.ColScroll)
	}
	savedDoneScroll := kt.ColScroll[4]

	// Delivery and unknown tasks appear between refreshes: Готово shifts 4 -> 5, preserving selection and scroll.
	applyTasks(now.Add(time.Second), done1, done2, done3, deliv1, unk1)
	assertKanbanColState(t, "after delivery appeared", kt, 5, "done", done3.ID)
	if kt.ColScroll[4] != 0 || kt.ColScroll[5] != savedDoneScroll {
		t.Fatalf("scroll leaked across delivery/done boundary: got %v (want delivery=0, done=%d)", kt.ColScroll, savedDoneScroll)
	}

	// Delivery disappears again: Готово shifts back 5 -> 4, preserving selection and scroll.
	applyTasks(now.Add(2*time.Second), done1, done2, done3)
	assertKanbanColState(t, "after delivery disappeared", kt, 4, "done", done3.ID)
	if kt.ColScroll[4] != savedDoneScroll {
		t.Fatalf("scroll lost after delivery disappeared: got %v want %d", kt.ColScroll, savedDoneScroll)
	}

	// Empty active Готово column also tracks its logical column ID when Поставка appears.
	applyTasks(now.Add(3 * time.Second))
	for range 4 {
		s.HandleKey(Key{Code: KeyRight}, 18)
	}
	assertKanbanColState(t, "empty Готово", kt, 4, "done", "")
	applyTasks(now.Add(4*time.Second), deliv1)
	assertKanbanColState(t, "empty Готово after delivery arrived", kt, 5, "done", "")

	// Query transitions reset ActiveCol so moving to a page with delivery never lands on Поставка by stale index.
	kt.beginQueryTransition()
	if kt.ActiveCol != 0 || kt.ActiveColID != "" {
		t.Fatalf("beginQueryTransition must reset ActiveCol/ActiveColID, got col=%d id=%q", kt.ActiveCol, kt.ActiveColID)
	}

	// Short terminal (80x8) with pagination banner leaves only one card row (availRows=1);
	// selected card title & cursor must remain visible instead of being overwritten by "▼ ещё".
	s.ApplyKanbanTasks(KanbanTasksUpdate{
		QueryKey:  kt.queryKey(0),
		Report:    store.KanbanTasksReport{AsOf: now.Add(5 * time.Second).Format(time.RFC3339Nano), Projects: sampleKanbanProjects(), Tasks: []store.KanbanTaskItem{done1, done2, done3}, Truncated: true, NextAfter: "cur-2"},
		FetchedAt: now.Add(5 * time.Second),
	})
	shortFrame := strings.Join(RenderPlainLines(s, 80, 8, now.Add(5*time.Second)), "\n")
	if !strings.Contains(shortFrame, "▸ Готовая 1") {
		t.Fatalf("short 80x8 paginated terminal hid selected card:\n%s", shortFrame)
	}
}

func TestKanbanHeaderSummaryDeduplicatesMultiCardRequestAndMarksPagination(t *testing.T) {
	now := time.Date(2026, 12, 28, 19, 10, 0, 0, time.UTC)
	s := NewState("http://127.0.0.1:7331")
	s.ApplySnapshot(OverviewSnapshot{FetchedAt: now}, nil)
	s.openKanbanTasks("")
	kt := s.CurrentView().KanbanTasks
	qKey := kt.queryKey(0)

	// One open request with 3 cards all sharing OpenQuestions=1 must count as 1 attention and 1 active, not 3.
	// Closed requests with lingering PlanApproval or UnknownProtocol must NOT count toward attention.
	tasks := []store.KanbanTaskItem{
		{ID: "card:a", Kind: "card", ProjectID: kanbanProjA, ProjectName: "Alpha", RequestID: kanbanReq1, RequestState: "in_progress", Title: "Карта A", BoardStage: "development", OpenQuestions: 1},
		{ID: "card:b", Kind: "card", ProjectID: kanbanProjA, ProjectName: "Alpha", RequestID: kanbanReq1, RequestState: "in_progress", Title: "Карта B", BoardStage: "review", OpenQuestions: 1},
		{ID: "card:c", Kind: "card", ProjectID: kanbanProjA, ProjectName: "Alpha", RequestID: kanbanReq1, RequestState: "in_progress", Title: "Карта C", BoardStage: "done", OpenQuestions: 1},
		{
			ID: "card:d", Kind: "card", ProjectID: kanbanProjA, ProjectName: "Alpha", RequestID: kanbanReq2,
			RequestState: domain.RequestClosedExternal, ClosedExternal: true, UnknownProtocol: true,
			PlanApproval: &domain.RequestPlanApproval{Required: true, Status: domain.PlanApprovalAwaitingApproval},
			Title:        "Закрытая", BoardStage: "done",
		},
	}
	s.ApplyKanbanTasks(KanbanTasksUpdate{
		QueryKey:  qKey,
		Report:    store.KanbanTasksReport{AsOf: now.Format(time.RFC3339Nano), Projects: sampleKanbanProjects(), Tasks: tasks},
		FetchedAt: now,
	})
	frame := strings.Join(RenderPlainLines(s, 120, 24, now), "\n")
	if !strings.Contains(frame, "Внимание: 1 · В работе: 1 · Выполнено: 0 · Закрыто извне: 1") {
		t.Fatalf("expected deduplicated summary line separating done vs closed_external and excluding closed attention, got:\n%s", frame)
	}
	if strings.Contains(frame, "На стр.:") {
		t.Fatalf("non-paginated board must not show page-scoped prefix:\n%s", frame)
	}

	// Truncated page explicitly marks summary as page-scoped and separates done/closed_external/rejected.
	tasksWithAllClosed := append(append([]store.KanbanTaskItem(nil), tasks...),
		store.KanbanTaskItem{
			ID: "card:e", Kind: "card", ProjectID: kanbanProjA, ProjectName: "Alpha", RequestID: "33333333-3333-4333-8333-333333333333",
			RequestState: "done", Title: "Выполненная", BoardStage: "done",
		},
		store.KanbanTaskItem{
			ID: "card:f", Kind: "card", ProjectID: kanbanProjA, ProjectName: "Alpha", RequestID: "44444444-4444-4444-8444-444444444444",
			RequestState: "rejected", Title: "Отклонённая", BoardStage: "done",
		},
	)
	s.ApplyKanbanTasks(KanbanTasksUpdate{
		QueryKey:  qKey,
		Report:    store.KanbanTasksReport{AsOf: now.Format(time.RFC3339Nano), Projects: sampleKanbanProjects(), Tasks: tasksWithAllClosed, Truncated: true, NextAfter: "cursor-2"},
		FetchedAt: now.Add(time.Second),
	})
	truncFrame := strings.Join(RenderPlainLines(s, 120, 24, now), "\n")
	if !strings.Contains(truncFrame, "На стр.: Внимание: 1 · В работе: 1 · Выполнено: 1 · Закрыто извне: 1 · Отклонено: 1") {
		t.Fatalf("expected page-scoped summary separating done/closed_external/rejected, got:\n%s", truncFrame)
	}

	// Stale review SHA marker "(другой SHA)" applies only to single-card direct mode,
	// not multi-card coordinator requests where an integrated review SHA naturally differs from one card's SHA.
	directMismatch := strings.Join(formatTaskPreviewDetails(store.KanbanTaskItem{
		ExecutionMode: domain.ExecutionModeDirect,
		RequestState:  "in_progress",
		CardRevision:  strings.Repeat("a", 40),
		LatestReview:  &store.OverviewReview{State: domain.RequestReviewPassed, Round: 1, Revision: strings.Repeat("b", 40)},
	}, now, now, ""), " | ")
	if !strings.Contains(directMismatch, "(другой SHA)") {
		t.Fatalf("expected (другой SHA) on direct review SHA mismatch, got %q", directMismatch)
	}
	coordMultiCard := strings.Join(formatTaskPreviewDetails(store.KanbanTaskItem{
		ExecutionMode: domain.ExecutionModeCoordinator,
		RequestState:  "in_progress",
		CardRevision:  strings.Repeat("a", 40),
		LatestReview:  &store.OverviewReview{State: domain.RequestReviewPassed, Round: 1, Revision: strings.Repeat("b", 40)},
	}, now, now, ""), " | ")
	if strings.Contains(coordMultiCard, "(другой SHA)") {
		t.Fatalf("coordinator multi-card review must not falsely flag (другой SHA), got %q", coordMultiCard)
	}
}

func newKanbanFirstTestHandler(overviewPhase *atomic.Int64, pinnedSHA, wsBaseSHA, targetSHA, profVer, bearerVal string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/overview":
			goal := "Стартовый канбан"
			if overviewPhase.Load() > 0 {
				goal = "Обновлённый обзор"
			}
			_ = json.NewEncoder(w).Encode(store.OverviewReport{
				AsOf:     time.Now().UTC().Format(time.RFC3339Nano),
				Projects: []store.OverviewProject{{ID: kanbanProjA, Name: "Alpha", ReviewMode: domain.ReviewModeRevmux, HasRequests: true, OpenCount: 1}},
				OpenRequests: []store.OverviewOpenRequest{{
					ID: kanbanReq1, ProjectID: kanbanProjA,
					Goal: goal, State: "in_progress", CardVersionSum: 2, CardsTotal: 1,
					CreatedAt: time.Now().UTC().Format(time.RFC3339Nano),
				}},
				QueuedRequests: []store.OverviewOpenRequest{},
				DoneRequests:   []store.OverviewDoneRequest{},
				OpenQuestions:  []store.OverviewQuestion{},
				Blockers:       []store.OverviewBlocker{},
			})
		case "/v1/kanban/tasks":
			_ = json.NewEncoder(w).Encode(store.KanbanTasksReport{
				AsOf:     time.Now().UTC().Format(time.RFC3339Nano),
				Projects: []store.KanbanProject{{ID: kanbanProjA, Name: "Alpha", ReviewMode: domain.ReviewModeRevmux}},
				Tasks: []store.KanbanTaskItem{{
					ID: "card:" + kanbanCard1, Kind: "card", ProjectID: kanbanProjA, ProjectName: "Alpha",
					RequestID: kanbanReq1, RequestGoal: "Стартовый канбан", RequestState: "in_progress",
					CardID: strPtr(kanbanCard1), CardTitle: strPtr("Карточка один"), CardStage: strPtr("development"),
					Title: "Карточка один", BoardStage: "development",
				}},
			})
		case "/acp/v1/requests/" + kanbanReq1:
			_ = json.NewEncoder(w).Encode(domain.Request{
				ID: kanbanReq1, ProjectID: kanbanProjA, Goal: "Стартовый канбан",
				ProtocolVersion: domain.RequestProtocolReviewFlow, State: "in_progress",
				Coordinator: domain.Coordinator, PinnedBaseRevision: pinnedSHA,
				Workspace: &domain.RequestWorkspace{BaseRevision: wsBaseSHA, Branch: "artel/request/" + kanbanReq1, State: "ready"},
				ProfileOverrides: []domain.RequestProfileOverride{{
					RequestID: kanbanReq1, ScopeKind: domain.ProfileOverrideScopeRole, ScopeValue: domain.ExecutorRoleDeveloper,
					ProfileName: "pi-fast", ProfileVersion: profVer, AttemptNo: 2, UpdatedAt: "2026-12-28T19:00:00Z",
				}},
				ActiveCandidateCommit: &domain.RequestCandidateCommitSummary{
					ID: "cc-1", CardID: kanbanCard1, CardVersion: 2, AttemptNo: 2,
					Status: domain.CandidateCommitPrepared, TargetSHA: targetSHA,
					FailureReason: "утечка " + bearerVal, UpdatedAt: "2026-12-28T19:01:00Z",
				},
			})
		case "/acp/v1/requests/" + kanbanReq1 + "/cards":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []domain.RequestCard{{
					ID: kanbanCard1, RequestID: kanbanReq1, Title: "Карточка один", State: "development", Version: 2,
				}},
				"next_after": 0,
			})
		case "/v1/stats/requests/" + kanbanReq1:
			_ = json.NewEncoder(w).Encode(store.RequestMetricsReport{
				ProjectID: kanbanProjA, RequestID: kanbanReq1,
				Window: store.MetricsWindow{AsOf: time.Now().UTC().Format(time.RFC3339Nano)},
				Flow:   store.RequestFlow{State: "in_progress"},
			})
		case "/v1/kanban/requests/" + kanbanReq1 + "/files":
			_ = json.NewEncoder(w).Encode(RequestFilesSnapshot{Available: true, ObservedAt: time.Now().UTC().Format(time.RFC3339Nano)})
		case "/acp/v1/events":
			_ = json.NewEncoder(w).Encode(map[string]any{"instance_id": "inst-1", "events": []any{}, "has_more": false, "next_after": 0})
		case "/acp/v1/stream":
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			<-r.Context().Done()
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{}, "next_after": 0})
		}
	}
}

func TestKanbanFirstStartupEscToOverviewAndV060RequestDetails(t *testing.T) {
	pinnedSHA := strings.Repeat("a", 40)
	wsBaseSHA := strings.Repeat("b", 40)
	targetSHA := strings.Repeat("c", 40)
	profVer := strings.Repeat("e", 64)
	redactedMarker := "artel-kanban-first-test-value"

	var overviewPhase atomic.Int64
	srv := localtest.NewServer(t, newKanbanFirstTestHandler(&overviewPhase, pinnedSHA, wsBaseSHA, targetSHA, profVer, redactedMarker))
	defer srv.Close()

	client, err := NewClient(localtest.Daemon(t, srv.URL), redactedMarker)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	scr := &recordingScreen{w: 120, h: 32}
	keys := make(chan Key, 16)
	resize := make(chan os.Signal, 1)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	doneCh := make(chan error, 1)
	go func() {
		doneCh <- Run(ctx, client, scr, keys, resize, RunConfig{
			RefreshInterval: 60 * time.Millisecond,
			StartOnKanban:   true,
		})
	}()

	// 1. Starts directly on Kanban board (with Поставка hidden and summary shown).
	waitForScreenText(t, scr, "КАНБАН ЗАДАЧ")
	waitForScreenText(t, scr, "Карточка один")
	boardFrame := scr.LastFrame()
	if strings.Contains(boardFrame, "Поставка") || !strings.Contains(boardFrame, "Внимание: 0 · В работе: 1 · Выполнено: 0") {
		t.Fatalf("unexpected startup board frame:\n%s", boardFrame)
	}

	// 2. Enter opens ViewRequest showing v0.6.0 base, override, and candidate commit without leaking secret.
	keys <- Key{Code: KeyEnter}
	waitForScreenText(t, scr, "База worktree: "+ShortID(wsBaseSHA)+" · база при create: "+ShortID(pinnedSHA))
	reqFrame := scr.LastFrame()
	for _, want := range []string{"Профиль (override):", "разработчик → pi-fast", "попытка 2", "Фиксация кандидата:", "подготовлен к фиксации ветки", "SHA " + ShortID(targetSHA), "[СКРЫТО]"} {
		if !strings.Contains(reqFrame, want) {
			t.Fatalf("request detail missing %q:\n%s", want, reqFrame)
		}
	}
	if strings.Contains(reqFrame, redactedMarker) {
		t.Fatalf("redacted marker leaked in request detail:\n%s", reqFrame)
	}

	// 3. Esc returns to Kanban, then Esc moves to ViewMain and stays there after a real overview update applies.
	keys <- Key{Code: KeyEsc}
	waitForScreenText(t, scr, "КАНБАН ЗАДАЧ")
	keys <- Key{Code: KeyEsc}
	waitForScreenText(t, scr, "ВНИМАНИЕ ПО ВСЕМ ПРОЕКТАМ")
	overviewPhase.Store(1)
	waitForScreenText(t, scr, "Обновлённый обзор")
	if strings.Contains(scr.LastFrame(), "КАНБАН ЗАДАЧ") {
		t.Fatalf("applied overview refresh jumped back to Kanban:\n%s", scr.LastFrame())
	}

	// 4. Pressing b re-opens Kanban cleanly and q exits.
	keys <- Key{Code: KeyRune, Rune: 'b'}
	waitForScreenText(t, scr, "КАНБАН ЗАДАЧ")
	keys <- Key{Code: KeyRune, Rune: 'q'}
	select {
	case err := <-doneCh:
		if err != nil {
			t.Fatalf("Run error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Run did not exit on q")
	}
}

func TestStartupKanbanLoadsIndependentlyOfOverview(t *testing.T) {
	// Force /v1/overview 503 to be processed BEFORE /v1/kanban/tasks responds so
	// applyOverviewFailure exercises the race and must not cancel the board load.
	releaseKanban := make(chan struct{})
	var releaseOnce sync.Once

	srvErrOv := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/overview":
			w.WriteHeader(http.StatusServiceUnavailable)
		case "/v1/kanban/tasks":
			select {
			case <-releaseKanban:
			case <-r.Context().Done():
				return
			}
			_ = json.NewEncoder(w).Encode(store.KanbanTasksReport{
				AsOf:     time.Now().UTC().Format(time.RFC3339Nano),
				Projects: []store.KanbanProject{{ID: kanbanProjA, Name: "Alpha"}},
				Tasks: []store.KanbanTaskItem{{
					ID: "req:" + kanbanReq1, Kind: "request", ProjectID: kanbanProjA, ProjectName: "Alpha",
					RequestID: kanbanReq1, RequestGoal: "Видна без overview", RequestState: "todo",
					Title: "Видна без overview", BoardStage: "waiting",
				}},
			})
		case "/acp/v1/stream":
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			<-r.Context().Done()
		default:
			http.NotFound(w, r)
		}
	}))
	defer srvErrOv.Close()
	defer releaseOnce.Do(func() { close(releaseKanban) })

	c1, err := NewClient(localtest.Daemon(t, srvErrOv.URL), "tok-a")
	if err != nil {
		t.Fatal(err)
	}
	defer c1.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	scr1 := &recordingScreen{w: 110, h: 24}
	keys1 := make(chan Key, 4)
	done1 := make(chan error, 1)
	go func() {
		done1 <- Run(ctx, c1, scr1, keys1, nil, RunConfig{RefreshInterval: 100 * time.Millisecond, StartOnKanban: true})
	}()
	// Wait until the 503 overview failure has already been processed and rendered.
	waitForScreenText(t, scr1, "Связь потеряна")
	releaseOnce.Do(func() { close(releaseKanban) })
	waitForScreenText(t, scr1, "Видна без overview")
	keys1 <- Key{Code: KeyRune, Rune: 'q'}
	if err := <-done1; err != nil {
		t.Fatalf("Run with failing overview: %v", err)
	}
}

func TestViewRequestRuntimeMetaRefreshesWithStaticOverview(t *testing.T) {
	profVer := strings.Repeat("f", 64)
	targetSHA := strings.Repeat("9", 40)

	// With a static /v1/overview on an idle todo request (no file-poll),
	// GET /acp/v1/requests/{id} changes (switch-executor, candidate commit lifecycle,
	// and transient GET error warning) update ViewRequest automatically without r.
	var metaStage atomic.Int64
	srvMeta := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/overview":
			_ = json.NewEncoder(w).Encode(store.OverviewReport{
				AsOf:     "2026-12-28T19:00:00Z",
				Projects: []store.OverviewProject{{ID: kanbanProjA, Name: "Alpha", HasRequests: true, OpenCount: 1}},
				QueuedRequests: []store.OverviewOpenRequest{{
					ID: kanbanReq1, ProjectID: kanbanProjA, Goal: "Статичный overview", State: "todo", CreatedAt: "2026-12-28T19:00:00Z",
				}},
				OpenRequests:  []store.OverviewOpenRequest{},
				DoneRequests:  []store.OverviewDoneRequest{},
				OpenQuestions: []store.OverviewQuestion{},
				Blockers:      []store.OverviewBlocker{},
			})
		case "/v1/kanban/tasks":
			_ = json.NewEncoder(w).Encode(store.KanbanTasksReport{
				AsOf:     "2026-12-28T19:00:00Z",
				Projects: []store.KanbanProject{{ID: kanbanProjA, Name: "Alpha"}},
				Tasks: []store.KanbanTaskItem{{
					ID: "req:" + kanbanReq1, Kind: "request", ProjectID: kanbanProjA, ProjectName: "Alpha",
					RequestID: kanbanReq1, RequestGoal: "Статичный overview", RequestState: "todo",
					Title: "Статичный overview", BoardStage: "waiting",
				}},
			})
		case "/acp/v1/requests/" + kanbanReq1:
			if metaStage.Load() == 3 {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			req := domain.Request{
				ID: kanbanReq1, ProjectID: kanbanProjA, Goal: "Статичный overview",
				State: "todo", Coordinator: domain.Coordinator,
			}
			switch metaStage.Load() {
			case 0:
				req.ActiveCandidateCommit = &domain.RequestCandidateCommitSummary{
					ID: "cc-1", CardID: kanbanCard1, CardVersion: 1, AttemptNo: 1,
					Status: domain.CandidateCommitSubmitted, UpdatedAt: "2026-12-28T19:00:00Z",
				}
			case 1:
				req.ProfileOverrides = []domain.RequestProfileOverride{{
					RequestID: kanbanReq1, ScopeKind: domain.ProfileOverrideScopeRole, ScopeValue: domain.ExecutorRoleDeveloper,
					ProfileName: "codex-alt", ProfileVersion: profVer, AttemptNo: 2, UpdatedAt: "2026-12-28T19:01:00Z",
				}}
				req.ActiveCandidateCommit = &domain.RequestCandidateCommitSummary{
					ID: "cc-1", CardID: kanbanCard1, CardVersion: 1, AttemptNo: 2,
					Status: domain.CandidateCommitPrepared, TargetSHA: targetSHA, UpdatedAt: "2026-12-28T19:01:00Z",
				}
			case 2:
				req.ProfileOverrides = []domain.RequestProfileOverride{{
					RequestID: kanbanReq1, ScopeKind: domain.ProfileOverrideScopeRole, ScopeValue: domain.ExecutorRoleDeveloper,
					ProfileName: "codex-alt", ProfileVersion: profVer, AttemptNo: 2, UpdatedAt: "2026-12-28T19:01:00Z",
				}}
			}
			_ = json.NewEncoder(w).Encode(req)
		case "/v1/stats/requests/" + kanbanReq1:
			_ = json.NewEncoder(w).Encode(store.RequestMetricsReport{
				ProjectID: kanbanProjA, RequestID: kanbanReq1,
				Window: store.MetricsWindow{AsOf: "2026-12-28T19:00:00Z"},
				Flow:   store.RequestFlow{State: "todo"},
			})
		case "/acp/v1/stream":
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			<-r.Context().Done()
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{}, "next_after": 0})
		}
	}))
	defer srvMeta.Close()

	c2, err := NewClient(localtest.Daemon(t, srvMeta.URL), "tok-b")
	if err != nil {
		t.Fatal(err)
	}
	defer c2.Close()
	ctx2, cancel2 := context.WithCancel(t.Context())
	defer cancel2()

	scr2 := &recordingScreen{w: 120, h: 30}
	keys2 := make(chan Key, 8)
	done2 := make(chan error, 1)
	go func() {
		done2 <- Run(ctx2, c2, scr2, keys2, nil, RunConfig{
			RefreshInterval:    50 * time.Millisecond,
			ReportLiveInterval: 60 * time.Millisecond,
			StartOnKanban:      true,
		})
	}()
	waitForScreenText(t, scr2, "Статичный overview")
	keys2 <- Key{Code: KeyEnter}
	waitForScreenText(t, scr2, "ожидает фиксации демоном")

	metaStage.Store(1)
	waitForScreenText(t, scr2, "разработчик → codex-alt")
	waitForScreenText(t, scr2, "подготовлен к фиксации ветки")

	metaStage.Store(2)
	deadline := time.Now().Add(3 * time.Second)
	for strings.Contains(scr2.LastFrame(), "Фиксация кандидата:") && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if strings.Contains(scr2.LastFrame(), "Фиксация кандидата:") {
		t.Fatalf("cleared ActiveCandidateCommit remained stale on ViewRequest:\n%s", scr2.LastFrame())
	}

	// Transient GET show failure warns while preserving previously loaded overrides.
	metaStage.Store(3)
	waitForScreenText(t, scr2, "метаданные запроса (показаны прежние данные)")
	if !strings.Contains(scr2.LastFrame(), "разработчик → codex-alt") {
		t.Fatalf("transient metadata failure wiped previously loaded overrides:\n%s", scr2.LastFrame())
	}

	keys2 <- Key{Code: KeyRune, Rune: 'q'}
	if err := <-done2; err != nil {
		t.Fatalf("Run meta refresh: %v", err)
	}
}

func newClosureTransitionHandler(closed *atomic.Bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		isClosed := closed.Load()
		switch r.URL.Path {
		case "/v1/overview":
			// Deliberately keep overview lagging behind at in_progress so the combined
			// metrics+meta poll observes closure first.
			_ = json.NewEncoder(w).Encode(store.OverviewReport{
				AsOf:     "2026-12-28T19:00:00Z",
				Projects: []store.OverviewProject{{ID: kanbanProjA, Name: "Alpha", HasRequests: true, OpenCount: 1}},
				OpenRequests: []store.OverviewOpenRequest{{
					ID: kanbanReq1, ProjectID: kanbanProjA, Goal: "Закрытие до overview", State: "in_progress",
					CardVersionSum: 1, CardsTotal: 1, CreatedAt: "2026-12-28T19:00:00Z",
					Running: &store.OverviewRunning{Participant: kanbanCard1, Role: "developer", ClaimID: "claim-live"},
				}},
				QueuedRequests: []store.OverviewOpenRequest{},
				DoneRequests:   []store.OverviewDoneRequest{},
				OpenQuestions:  []store.OverviewQuestion{},
				Blockers:       []store.OverviewBlocker{},
			})
		case "/v1/kanban/tasks":
			_ = json.NewEncoder(w).Encode(store.KanbanTasksReport{
				AsOf:     "2026-12-28T19:00:00Z",
				Projects: []store.KanbanProject{{ID: kanbanProjA, Name: "Alpha"}},
				Tasks: []store.KanbanTaskItem{{
					ID: "card:" + kanbanCard1, Kind: "card", ProjectID: kanbanProjA, ProjectName: "Alpha",
					RequestID: kanbanReq1, RequestGoal: "Закрытие до overview", RequestState: "in_progress",
					CardID: strPtr(kanbanCard1), Title: "Финальная карта", BoardStage: "review",
				}},
			})
		case "/acp/v1/requests/" + kanbanReq1:
			st := "in_progress"
			var res *domain.RequestResult
			if isClosed {
				st = "done"
				res = &domain.RequestResult{Summary: "Итог готов", Revision: strings.Repeat("7", 40)}
			}
			_ = json.NewEncoder(w).Encode(domain.Request{
				ID: kanbanReq1, ProjectID: kanbanProjA, Goal: "Закрытие до overview",
				State: st, Coordinator: domain.Coordinator, Result: res,
			})
		case "/acp/v1/requests/" + kanbanReq1 + "/cards":
			cardState := "review"
			if isClosed {
				cardState = "done"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []domain.RequestCard{{
					ID: kanbanCard1, RequestID: kanbanReq1, Title: "Финальная карта", State: cardState, Version: 2,
				}},
				"next_after": 0,
			})
		case "/v1/stats/requests/" + kanbanReq1:
			st := "in_progress"
			if isClosed {
				st = "done"
			}
			_ = json.NewEncoder(w).Encode(store.RequestMetricsReport{
				ProjectID: kanbanProjA, RequestID: kanbanReq1,
				Window: store.MetricsWindow{AsOf: "2026-12-28T19:05:00Z"},
				Flow:   store.RequestFlow{State: st},
			})
		case "/v1/kanban/requests/" + kanbanReq1 + "/files":
			if isClosed {
				_ = json.NewEncoder(w).Encode(RequestFilesSnapshot{
					ObservedAt:        "2026-12-28T19:05:00Z",
					ProjectID:         kanbanProjA,
					RequestID:         kanbanReq1,
					Available:         false,
					UnavailableReason: "request_not_active",
					Files:             []string{},
				})
			} else {
				_ = json.NewEncoder(w).Encode(RequestFilesSnapshot{
					ObservedAt: "2026-12-28T19:00:00Z",
					ProjectID:  kanbanProjA,
					RequestID:  kanbanReq1,
					Available:  true,
					Files:      []string{"internal/a.go"},
				})
			}
		case "/acp/v1/stream":
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			<-r.Context().Done()
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{}, "next_after": 0})
		}
	}
}

func TestViewRequestClosureObservedByMetaPollReloadsFinalCardsWithoutCachingStale(t *testing.T) {
	for _, tc := range []struct {
		name               string
		reportLiveInterval time.Duration
		filesInterval      time.Duration
	}{
		{name: "meta_poll_first", reportLiveInterval: 60 * time.Millisecond, filesInterval: 10 * time.Second},
		{name: "file_poll_first", reportLiveInterval: 10 * time.Second, filesInterval: 40 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var closed atomic.Bool
			srv := localtest.NewServer(t, newClosureTransitionHandler(&closed))
			defer srv.Close()

			client, err := NewClient(localtest.Daemon(t, srv.URL), "tok-close")
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			scr := &recordingScreen{w: 120, h: 32}
			keys := make(chan Key, 8)
			doneCh := make(chan error, 1)
			go func() {
				doneCh <- Run(ctx, client, scr, keys, nil, RunConfig{
					RefreshInterval:      50 * time.Millisecond,
					ReportLiveInterval:   tc.reportLiveInterval,
					FilesRefreshInterval: tc.filesInterval,
					StartOnKanban:        true,
				})
			}()

			waitForScreenText(t, scr, "Финальная карта")
			keys <- Key{Code: KeyEnter}
			waitForScreenText(t, scr, "[ревью] Финальная карта")

			// Request closes while overview still lags at in_progress: neither meta-poll nor
			// file-poll may cache done + stale [ревью] card; both must reload final cards.
			closed.Store(true)
			waitForScreenText(t, scr, "[готова] Финальная карта")

			// Reopening ViewRequest without pressing 'r' must still show the final [готова] card.
			keys <- Key{Code: KeyEsc}
			waitForScreenText(t, scr, "КАНБАН ЗАДАЧ")
			keys <- Key{Code: KeyEnter}
			waitForScreenText(t, scr, "[готова] Финальная карта")

			keys <- Key{Code: KeyRune, Rune: 'q'}
			if err := <-doneCh; err != nil {
				t.Fatalf("Run closure transition: %v", err)
			}
		})
	}
}

// Observable failure: TUI Kanban board, preview, and tree view must honestly
// distinguish active review, accepted legacy review wait, unaccepted
// task_result_v1 repeat-stop (NEVER claiming acceptance!), accepted MR wait,
// external completion awaiting closure, and closed_external (NEVER done).
func TestKanbanHonestReviewAndExternalClosureStatuses(t *testing.T) {
	now := time.Date(2027, 1, 1, 15, 0, 0, 0, time.UTC)
	cardChecking := "c1111111-1111-4111-8111-111111111111"
	cardRepeat := "c2222222-1111-4111-8111-111111111111"
	cardMR := "c3333333-1111-4111-8111-111111111111"
	cardLegacyAcc := "c4444444-1111-4111-8111-111111111111"
	reqTR := "a1111111-1111-4111-8111-111111111111"
	reqLeg := "a2222222-1111-4111-8111-111111111111"
	reqExtWait := "a3333333-1111-4111-8111-111111111111"
	reqExtClosed := "a4444444-1111-4111-8111-111111111111"

	itemChecking := store.KanbanTaskItem{
		ID: "card:" + cardChecking, Kind: "card", ProjectID: kanbanProjA, ProjectName: "Alpha",
		RequestID: reqTR, RequestShortID: 110, RequestGoal: "MVP flow", RequestState: "in_progress",
		ProtocolVersion: domain.RequestProtocolTaskResult,
		CardID:          &cardChecking, CardShortID: 111, Title: "Проверяемая задача", BoardStage: "review",
		ActiveReview: &store.OverviewReview{ID: "rev-1", Round: 1, State: domain.RequestReviewRunning},
	}
	itemRepeat := store.KanbanTaskItem{
		ID: "card:" + cardRepeat, Kind: "card", ProjectID: kanbanProjA, ProjectName: "Alpha",
		RequestID: reqTR, RequestShortID: 110, RequestGoal: "MVP flow", RequestState: "in_progress",
		ProtocolVersion: domain.RequestProtocolTaskResult,
		CardID:          &cardRepeat, CardShortID: 112, Title: "Повторная остановка", BoardStage: "review",
		CardReviewStatus: domain.CardReviewStatusPendingReview,
		Blocked: &store.KanbanBlocker{
			Participant: cardRepeat, Role: "developer", BlockSource: domain.RequestBlockSourceReview, BlockerKind: "review_failed",
		},
		ReviewBudget: &domain.KanbanReviewBudgetSummary{
			ConsumedRounds: 2, EffectiveMaxRounds: 5, OwnerGrantsRemaining: 3,
			RepeatStopActive: true, RepeatStopCause: "heuristic repeat: auth.go",
		},
	}
	itemMR := store.KanbanTaskItem{
		ID: "card:" + cardMR, Kind: "card", ProjectID: kanbanProjA, ProjectName: "Alpha",
		RequestID: reqTR, RequestShortID: 110, RequestGoal: "MVP flow", RequestState: "in_progress",
		ProtocolVersion: domain.RequestProtocolTaskResult,
		CardID:          &cardMR, CardShortID: 113, Title: "Ждёт публикации MR", BoardStage: "delivery",
		CardResultState: &domain.CardResultState{
			CardID: cardMR, AcceptedResultVersion: 1, AcceptanceState: domain.CardAcceptanceStateAccepted,
			DeliveryTarget: domain.DeliveryTargetMR, PublicationState: domain.CardPublicationStateAwaitingPublishApproval,
		},
	}
	itemLegacyAccepted := store.KanbanTaskItem{
		ID: "card:" + cardLegacyAcc, Kind: "card", ProjectID: kanbanProjA, ProjectName: "Alpha",
		RequestID: reqLeg, RequestShortID: 120, RequestGoal: "Legacy accepted", RequestState: "in_progress",
		ProtocolVersion: domain.RequestProtocolReviewFlow,
		CardID:          &cardLegacyAcc, CardShortID: 121, Title: "Принятая legacy", BoardStage: "review",
		CardReviewStatus: domain.CardReviewStatusAccepted,
		ReviewBudget: &domain.KanbanReviewBudgetSummary{
			ConsumedRounds: 5, EffectiveMaxRounds: 5, OwnerGrantsRemaining: 3, Exhausted: true,
		},
	}
	itemExtWait := store.KanbanTaskItem{
		ID: "req:" + reqExtWait, Kind: "request", ProjectID: kanbanProjA, ProjectName: "Alpha",
		RequestID: reqExtWait, RequestShortID: 130, RequestGoal: "Ждёт закрытия извне", RequestState: "in_progress",
		Title: "Ждёт закрытия извне", BoardStage: "review",
		ExternalCompletionRecorded: true, ExternalCompletionRevision: strings.Repeat("e", 40),
	}
	itemExtClosed := store.KanbanTaskItem{
		ID: "req:" + reqExtClosed, Kind: "request", ProjectID: kanbanProjA, ProjectName: "Alpha",
		RequestID: reqExtClosed, RequestShortID: 140, RequestGoal: "Закрыто внешне", RequestState: domain.RequestClosedExternal,
		Title: "Закрыто внешне", BoardStage: "closed_external", ClosedExternal: true,
		ExternalCompletionRecorded: true, ExternalCompletionRevision: strings.Repeat("f", 40),
	}

	assertTaskPrimaryAndPreview := func(item store.KanbanTaskItem, wantPrimary, wantDetail, forbidPrimary string) {
		t.Helper()
		primary, _ := formatTaskPrimaryLine(item, now, now)
		if !strings.Contains(primary, wantPrimary) {
			t.Fatalf("item %s primary=%q missing %q", item.Title, primary, wantPrimary)
		}
		if forbidPrimary != "" && strings.Contains(primary, forbidPrimary) {
			t.Fatalf("item %s primary=%q must NOT contain %q", item.Title, primary, forbidPrimary)
		}
		details := strings.Join(formatTaskPreviewDetails(item, now, now, ""), " · ")
		if !strings.Contains(details, wantDetail) {
			t.Fatalf("item %s details=%q missing %q", item.Title, details, wantDetail)
		}
	}

	assertTaskPrimaryAndPreview(itemChecking, "Ревью r1: идёт", "проверяется (адресат: система)", "Принято")
	assertTaskPrimaryAndPreview(itemRepeat, "Остановка ревью (повтор 2/5 · ост. 3)", "остановка ревью задачи: повтор причины (2/5 · ост. 3 · не принята · адресат: владелец", "Принято")
	itemExhausted := itemRepeat
	itemExhausted.Title = "Лимит раундов"
	itemExhausted.ReviewBudget = &domain.KanbanReviewBudgetSummary{
		ConsumedRounds: 5, EffectiveMaxRounds: 5, OwnerGrantsRemaining: 3, Exhausted: true,
	}
	assertTaskPrimaryAndPreview(itemExhausted, "Лимит ревью (5/5 · владелец)", "лимит ревью исчерпан (5/5 · задача не принята · ждёт решения по ревью · адресат: владелец)", "повтор")
	assertTaskPrimaryAndPreview(itemMR, "Принято (v1) · ждёт MR", "ждёт публикации MR", "")
	assertTaskPrimaryAndPreview(itemLegacyAccepted, "Принято · ждёт ревью (Влад.)", "принято, ждёт решения по ревью", "")
	assertTaskPrimaryAndPreview(itemExtWait, "Внешн. итог · ждёт закрытия", "внешний результат записан", "Закрыт извне")
	assertTaskPrimaryAndPreview(itemExtClosed, "Закрыт извне", "закрыто внешне (не done)", "Готово")

	// Tree view renders concrete card stages and request tags cleanly (distinguishing repeat-stop, limit, and running review).
	if line := formatKanbanTreeCardLine(itemChecking, false, false, 120, "").text; !strings.Contains(line, "[проверяется]") {
		t.Fatalf("tree checking card missing [проверяется]: %s", line)
	}
	if line := formatKanbanTreeCardLine(itemRepeat, false, false, 120, "").text; !strings.Contains(line, "! повтор ревью (2/5 · ост. 3 · владелец)") || strings.Contains(line, "Принято") {
		t.Fatalf("tree repeat-stop card unexpected: %s", line)
	}
	if line := formatKanbanTreeCardLine(itemExhausted, false, false, 120, "").text; !strings.Contains(line, "! лимит ревью (5/5 · владелец)") || strings.Contains(line, "повтор") {
		t.Fatalf("tree exhausted-limit card unexpected: %s", line)
	}
	if line := formatKanbanTreeCardLine(itemMR, true, false, 120, "").text; !strings.Contains(line, "[ждёт MR]") {
		t.Fatalf("tree MR wait card missing [ждёт MR]: %s", line)
	}
	if tags := kanbanTreeRequestTags(&kanbanRequestGroup{RequestState: "in_progress", PrimaryTask: itemExtWait}); !slices.Contains(tags, "внешн. итог → закрыть") {
		t.Fatalf("tree external-wait request tags unexpected: %v", tags)
	}
	if tags := kanbanTreeRequestTags(&kanbanRequestGroup{RequestState: domain.RequestClosedExternal, PrimaryTask: itemExtClosed}); !slices.Contains(tags, "закрыто внешне") {
		t.Fatalf("tree closed_external request tags unexpected: %v", tags)
	}

	assertKanbanHonestStatusEdgeCombinations(t, now, itemChecking, itemRepeat, itemLegacyAccepted, itemExtWait)
}

func assertKanbanHonestStatusEdgeCombinations(t *testing.T, now time.Time, itemChecking, itemRepeat, itemLegacyAccepted, itemExtWait store.KanbanTaskItem) {
	t.Helper()
	// Real Kanban combinations: Exhausted=true alongside active or passed final round
	// must NOT claim "ждёт решения по ревью" or awaiting owner decision.
	itemRunningFinal := itemChecking
	itemRunningFinal.ReviewBudget = &domain.KanbanReviewBudgetSummary{ConsumedRounds: 5, EffectiveMaxRounds: 5, Exhausted: true}
	if det := strings.Join(formatTaskPreviewDetails(itemRunningFinal, now, now, ""), " · "); strings.Contains(det, "ждёт решения по ревью") {
		t.Fatalf("running 5/5 card review must NOT claim awaiting owner decision: %s", det)
	}
	assertKanbanHonestStatusCandidatePassAndOptionalReview(t, now, itemChecking, itemRepeat)
	itemLegacyPassedFinal := itemLegacyAccepted
	itemLegacyPassedFinal.LatestReview = &store.OverviewReview{ID: "rev-5", Round: 5, State: domain.RequestReviewPassed}
	if isItemAwaitingOwnerReviewDecision(itemLegacyPassedFinal) {
		t.Fatalf("passed 5/5 legacy review must NOT be treated as awaiting owner review decision")
	}
	// Running candidate_review consuming the last round (ActiveReview==nil, Exhausted==true) suppresses owner exhaustion guidance.
	itemRunningCandFinal := itemChecking
	itemRunningCandFinal.ActiveReview = nil
	itemRunningCandFinal.ActiveTechOp = &domain.KanbanTechOpSummary{
		ID: "op-5", Kind: domain.TechOpKindCandidateReview, Status: domain.TechOpStatusRunning, AttemptNo: 2, BudgetConsumed: true,
	}
	itemRunningCandFinal.ReviewBudget = &domain.KanbanReviewBudgetSummary{ConsumedRounds: 5, EffectiveMaxRounds: 5, Exhausted: true}
	if det := strings.Join(formatTaskPreviewDetails(itemRunningCandFinal, now, now, ""), " · "); !strings.Contains(det, "проверяется") || strings.Contains(det, "ждёт решения по ревью") {
		t.Fatalf("running final candidate_review must show проверяется without awaiting owner guidance: %s", det)
	}
	if sec, _ := formatTaskSecondaryLine(itemRunningCandFinal, false); strings.Contains(sec, "лимит") {
		t.Fatalf("running final candidate_review must NOT show [Ревью 5/5 · лимит] badge: %s", sec)
	}
	// Active acceptance checks (card_check) render as проверяется in preview and tree view.
	itemAccChecks := itemChecking
	itemAccChecks.ActiveReview = nil
	itemAccChecks.BoardStage = "testing"
	itemAccChecks.StageDetail = "card_check"
	itemAccChecks.ActiveAcceptanceChecks = true
	if det := strings.Join(formatTaskPreviewDetails(itemAccChecks, now, now, ""), " · "); !strings.Contains(det, "проверяется") {
		t.Fatalf("active acceptance checks must show проверяется in preview: %s", det)
	}
	if line := formatKanbanTreeCardLine(itemAccChecks, false, false, 120, "").text; !strings.Contains(line, "[проверяется]") {
		t.Fatalf("active acceptance checks must show [проверяется] in tree view: %s", line)
	}
	// Open request with external completion recorded must NOT suppress underlying card repeat-stop in preview.
	itemExtAndRepeat := itemRepeat
	itemExtAndRepeat.ExternalCompletionRecorded = true
	itemExtAndRepeat.ExternalCompletionRevision = strings.Repeat("e", 40)
	if det := strings.Join(formatTaskPreviewDetails(itemExtAndRepeat, now, now, ""), " · "); !strings.Contains(det, "внешний результат записан") || !strings.Contains(det, "остановка ревью задачи: повтор причины") {
		t.Fatalf("external completion note must not hide card repeat-stop in preview: %s", det)
	}
	// Terminal done/rejected requests with external_completion_recorded must NOT show awaiting-closure badge or preview hint.
	itemDoneWithExt := itemExtWait
	itemDoneWithExt.RequestState = "done"
	itemDoneWithExt.BoardStage = "done"
	if sec, _ := formatTaskSecondaryLine(itemDoneWithExt, false); strings.Contains(sec, "Внешн. итог") {
		t.Fatalf("done request must NOT show [Внешн. итог] warning badge: %s", sec)
	}
	if det := strings.Join(formatTaskPreviewDetails(itemDoneWithExt, now, now, ""), " · "); strings.Contains(det, "ждёт закрытия извне") {
		t.Fatalf("done request must NOT show external-closure wait hint: %s", det)
	}
}

func assertKanbanHonestStatusCandidatePassAndOptionalReview(t *testing.T, now time.Time, itemChecking, itemRepeat store.KanbanTaskItem) {
	t.Helper()
	passedTrue := true
	passedFalse := false
	reqFalse := false
	itemPassedFinal := itemChecking
	itemPassedFinal.ActiveReview = nil
	itemPassedFinal.LatestReview = &store.OverviewReview{ID: "rev-5", Round: 5, State: domain.RequestReviewPassed}
	itemPassedFinal.ReviewBudget = &domain.KanbanReviewBudgetSummary{ConsumedRounds: 5, EffectiveMaxRounds: 5, Exhausted: true, CurrentCandidatePassed: &passedTrue}
	if det := strings.Join(formatTaskPreviewDetails(itemPassedFinal, now, now, ""), " · "); strings.Contains(det, "ждёт решения по ревью") {
		t.Fatalf("passed 5/5 card review must NOT claim awaiting owner decision: %s", det)
	}
	// Stale v1 pass (CurrentCandidatePassed=false) on resubmitted v2 (even on same SHA)
	// MUST surface awaiting-owner guidance in both preview and secondary badge.
	itemStalePassV2 := itemChecking
	itemStalePassV2.ActiveReview = nil
	itemStalePassV2.CardRevision = strings.Repeat("1", 40)
	itemStalePassV2.LatestReview = &store.OverviewReview{ID: "rev-1", Round: 1, State: domain.RequestReviewPassed, Revision: strings.Repeat("1", 40)}
	itemStalePassV2.ReviewBudget = &domain.KanbanReviewBudgetSummary{
		ConsumedRounds: 1, EffectiveMaxRounds: 1, OwnerGrantsRemaining: 3, Exhausted: true,
		CurrentCandidatePassed: &passedFalse,
	}
	if !isItemReviewBudgetAwaitingOwner(itemStalePassV2) {
		t.Fatalf("stale v1 pass on v2 must mark item as awaiting owner review decision")
	}
	if det := strings.Join(formatTaskPreviewDetails(itemStalePassV2, now, now, ""), " · "); !strings.Contains(det, "ждёт решения по ревью") {
		t.Fatalf("stale v1 pass on v2 must show awaiting owner decision in preview: %s", det)
	}
	if sec, _ := formatTaskSecondaryLine(itemStalePassV2, false); !strings.Contains(sec, "[Ревью 1/1 · лимит]") {
		t.Fatalf("stale v1 pass on v2 must show [Ревью 1/1 · лимит] secondary badge: %s", sec)
	}
	// Optional review (ReviewRequired=false) exhausted via candidate_review without repeat-stop
	// must NOT claim awaiting owner decision, while active repeat-stop STILL surfaces.
	itemOptCandExhausted := itemChecking
	itemOptCandExhausted.ActiveReview = nil
	itemOptCandExhausted.LatestReview = nil
	itemOptCandExhausted.ReviewBudget = &domain.KanbanReviewBudgetSummary{
		ReviewRequired: &reqFalse, ConsumedRounds: 1, EffectiveMaxRounds: 1, Exhausted: true,
		CurrentCandidatePassed: &passedFalse,
	}
	if isItemReviewBudgetAwaitingOwner(itemOptCandExhausted) {
		t.Fatalf("optional review (review_required=false) without repeat-stop must NOT await owner decision")
	}
	if det := strings.Join(formatTaskPreviewDetails(itemOptCandExhausted, now, now, ""), " · "); strings.Contains(det, "ждёт решения по ревью") {
		t.Fatalf("optional review without repeat-stop must NOT show awaiting owner decision in preview: %s", det)
	}
	if sec, _ := formatTaskSecondaryLine(itemOptCandExhausted, false); strings.Contains(sec, "лимит") {
		t.Fatalf("optional review without repeat-stop must NOT show [Ревью 1/1 · лимит] badge: %s", sec)
	}
	itemOptRepeat := itemRepeat
	itemOptRepeat.ReviewBudget = &domain.KanbanReviewBudgetSummary{
		ReviewRequired: &reqFalse, ConsumedRounds: 2, EffectiveMaxRounds: 5,
		RepeatStopActive: true, RepeatStopCause: "heuristic repeat: opt.go",
	}
	if !isItemReviewBudgetAwaitingOwner(itemOptRepeat) {
		t.Fatalf("optional review with active repeat-stop MUST still mark awaiting owner decision")
	}
	if sec, _ := formatTaskSecondaryLine(itemOptRepeat, false); !strings.Contains(sec, "[Ревью 2/5 · повтор]") {
		t.Fatalf("optional review with active repeat-stop must show repeat badge: %s", sec)
	}
}
