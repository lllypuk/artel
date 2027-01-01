package tui

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/localtest"
	"github.com/lllypuk/artel/internal/store"
)

func buildKanbanCardDiffTestState(reqID, cardID, legacyReqID, legacyCardID string) *State {
	now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	s := NewState("http://127.0.0.1:7331")
	s.Status = StatusFresh
	s.HasSnapshot = true
	_ = s.openKanbanTasks("")
	kt := s.CurrentView().KanbanTasks
	s.ApplyKanbanTasks(KanbanTasksUpdate{
		QueryKey: kt.queryKey(0), FetchedAt: now,
		Report: store.KanbanTasksReport{
			AsOf:     now.Format(time.RFC3339Nano),
			Projects: sampleKanbanProjects(),
			Tasks: []store.KanbanTaskItem{
				{
					ID: "card:" + cardID, Kind: "card", ProjectID: kanbanProjA, ProjectName: "Alpha",
					RequestID: reqID, RequestShortID: 10, ProtocolVersion: domain.RequestProtocolTaskResult,
					CardID: &cardID, CardShortID: 11, Title: "Task A isolated", BoardStage: "in_progress",
				},
				{
					ID: "card:" + legacyCardID, Kind: "card", ProjectID: kanbanProjA, ProjectName: "Alpha",
					RequestID: legacyReqID, RequestShortID: 12, ProtocolVersion: domain.RequestProtocolReviewFlow,
					CardID: &legacyCardID, CardShortID: 13, Title: "Legacy review flow card", BoardStage: "in_progress",
				},
			},
		},
	})
	kt.SelectedID = "card:" + cardID
	return s
}

// Observable failure (Navigator Finding #9): pressing 'd' on a task_result_v1
// card in Kanban must open the card-scoped diff endpoint (/cards/{card}/diff)
// with scope=task (toggling to chain via 'c'), rather than the parent request diff.
func TestKanbanTaskResultCardDiffHotkey(t *testing.T) {
	reqID := "11111111-1111-4111-8111-111111111111"
	cardID := "22222222-2222-4222-8222-222222222222"
	legacyReqID := "33333333-3333-4333-8333-333333333333"
	legacyCardID := "44444444-4444-4444-8444-444444444444"
	s := buildKanbanCardDiffTestState(reqID, cardID, legacyReqID, legacyCardID)

	act := s.HandleKey(Key{Code: KeyRune, Rune: 'd'}, 24)
	if act.Kind != ActionFetchDetail || act.View != ViewRequestDiff || act.RequestID != reqID || act.CardID != cardID || act.DiffScope != "task" {
		t.Fatalf("expected card-scoped ViewRequestDiff(scope=task), got %+v", act)
	}
	s.ApplyRequestDiff(RequestDiffUpdate{
		RequestID: reqID, CardID: cardID, Scope: "task",
		Patch: domain.RequestDiffPatch{Available: true, Range: "base..head", ChangedFiles: 1, Patch: "+isolated line"},
	})
	lines := renderRequestDiffBody(s, s.CurrentView(), 120, 20)
	if len(lines) == 0 || !strings.Contains(lines[0].text, "DIFF КАРТОЧКИ #11") {
		t.Fatalf("expected card diff header, got %+v", lines)
	}
	if chainAct := s.HandleKey(Key{Code: KeyRune, Rune: 'c'}, 24); chainAct.Kind != ActionFetchDetail || chainAct.CardID != cardID || chainAct.DiffScope != "chain" {
		t.Fatalf("expected card diff toggle to chain, got %+v", chainAct)
	}
	if backAct := s.HandleKey(Key{Code: KeyRune, Rune: 'c'}, 24); backAct.Kind != ActionFetchDetail || backAct.CardID != cardID || backAct.DiffScope != "task" {
		t.Fatalf("expected card diff toggle back to task, got %+v", backAct)
	}
	s.HandleKey(Key{Code: KeyEsc}, 24)
	s.CurrentView().KanbanTasks.SelectedID = "card:" + legacyCardID
	legacyAct := s.HandleKey(Key{Code: KeyRune, Rune: 'd'}, 24)
	if legacyAct.Kind != ActionFetchDetail || legacyAct.View != ViewRequestDiff || legacyAct.RequestID != legacyReqID || legacyAct.CardID != "" || legacyAct.DiffScope != "local" {
		t.Fatalf("expected legacy card 'd' to open request local diff, got %+v", legacyAct)
	}
}

func TestClientGetCardDiffScopes(t *testing.T) {
	reqID := "11111111-1111-4111-8111-111111111111"
	cardID := "22222222-2222-4222-8222-222222222222"
	var sawTask, sawChain atomic.Bool
	srv := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/requests/"+reqID+"/cards/"+cardID+"/diff" {
			http.Error(w, "wrong path: "+r.URL.Path, http.StatusNotFound)
			return
		}
		switch r.URL.Query().Get("scope") {
		case "task":
			sawTask.Store(true)
		case "chain":
			sawChain.Store(true)
		}
		_ = json.NewEncoder(w).Encode(domain.RequestDiffPatch{
			Available: true, Range: "base..head", ChangedFiles: 1, Patch: "+ok",
		})
	}))
	defer srv.Close()

	client, err := NewClient(localtest.Daemon(t, srv.URL), "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if p, err := client.GetCardDiff(context.Background(), reqID, cardID, "task"); err != nil || !p.Available || !sawTask.Load() {
		t.Fatalf("GetCardDiff(task) failed: p=%+v err=%v sawTask=%v", p, err, sawTask.Load())
	}
	if p, err := client.GetCardDiff(context.Background(), reqID, cardID, "chain"); err != nil || !p.Available || !sawChain.Load() {
		t.Fatalf("GetCardDiff(chain) failed: p=%+v err=%v sawChain=%v", p, err, sawChain.Load())
	}
}

// Observable failure: pressing Enter on a task_result_v1 card in Kanban and
// then 'd' inside ViewRequest previously opened GET /v1/requests/{id}/diff
// (showing base..base · файлов: 0 on the untouched coordinator branch).
// Conversely, pressing Enter on a multi-card Tree parent row MUST NOT silently
// bind the first card, and !Available responses MUST display localized reason + Note.
func TestTaskResultViewRequestAndTreeDiffBehavior(t *testing.T) {
	now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	reqID := "11111111-1111-4111-8111-111111111111"
	card1 := "22222222-2222-4222-8222-222222222222"
	card2 := "55555555-5555-4555-8555-555555555555"

	s := NewState("http://127.0.0.1:7331")
	s.Status = StatusFresh
	s.HasSnapshot = true
	_ = s.openKanbanTasks("")
	kt := s.CurrentView().KanbanTasks
	s.ApplyKanbanTasks(KanbanTasksUpdate{
		QueryKey: kt.queryKey(0), FetchedAt: now,
		Report: store.KanbanTasksReport{
			AsOf:     now.Format(time.RFC3339Nano),
			Projects: sampleKanbanProjects(),
			Tasks: []store.KanbanTaskItem{
				{
					ID: "card:" + card1, Kind: "card", ProjectID: kanbanProjA, ProjectName: "Alpha",
					RequestID: reqID, RequestShortID: 108, RequestGoal: "Inspect MVP", RequestState: "in_progress",
					ProtocolVersion: domain.RequestProtocolTaskResult,
					CardID:          &card1, CardShortID: 109, Title: "Card A", BoardStage: "review",
				},
				{
					ID: "card:" + card2, Kind: "card", ProjectID: kanbanProjA, ProjectName: "Alpha",
					RequestID: reqID, RequestShortID: 108, RequestGoal: "Inspect MVP", RequestState: "in_progress",
					ProtocolVersion: domain.RequestProtocolTaskResult,
					CardID:          &card2, CardShortID: 110, Title: "Card B", BoardStage: "development",
				},
			},
		},
	})
	kt.SelectedID = "card:" + card1

	// 1. Kanban card -> Enter -> ViewRequest refresh -> footer shows "d diff #109" -> 'd' opens card1 diff!
	enterAct := s.HandleKey(Key{Code: KeyEnter}, 24)
	if enterAct.Kind != ActionFetchDetail || enterAct.View != ViewRequest || enterAct.RequestID != reqID {
		t.Fatalf("expected ViewRequest fetch on Enter, got %+v", enterAct)
	}
	s.ApplyRequestDetail(RequestDetail{
		RequestID: reqID, ProjectName: "Alpha", Loaded: true,
		Request: &domain.Request{
			ID: reqID, ShortID: 108, ProjectID: kanbanProjA,
			ProtocolVersion: domain.RequestProtocolTaskResult, State: "in_progress", Goal: "Inspect MVP",
		},
		Cards: []domain.RequestCard{
			{ID: card1, ShortID: 109, RequestID: reqID, Title: "Card A updated", State: "review"},
			{ID: card2, ShortID: 110, RequestID: reqID, Title: "Card B", State: "development"},
		},
	})
	footer := formatRequestFooter(s, s.CurrentView(), 120).text
	if !strings.Contains(footer, "d diff #109") {
		t.Fatalf("expected ViewRequest footer to show card diff hotkey #109, got %q", footer)
	}
	diffAct := s.HandleKey(Key{Code: KeyRune, Rune: 'd'}, 24)
	if diffAct.Kind != ActionFetchDetail || diffAct.View != ViewRequestDiff || diffAct.CardID != card1 || diffAct.DiffScope != "task" {
		t.Fatalf("expected ViewRequest 'd' from card #109 to open card diff, got %+v", diffAct)
	}
	if s.CurrentView().RequestDiff.CardTitle != "Card A updated" {
		t.Fatalf("expected refreshed card title, got %q", s.CurrentView().RequestDiff.CardTitle)
	}

	assertTaskResultTreeParentAndUnavailableDiffRender(t, s, reqID, card1)
}

func assertTaskResultTreeParentAndUnavailableDiffRender(t *testing.T, s *State, reqID, card1 string) {
	t.Helper()
	// Back to Kanban -> switch to Tree view ('v'), select parent row #108 -> Enter -> 'd' MUST NOT pick card1!
	_ = s.HandleKey(Key{Code: KeyEsc}, 24)
	_ = s.HandleKey(Key{Code: KeyEsc}, 24)
	_ = s.HandleKey(Key{Code: KeyRune, Rune: 'v'}, 24)
	kt := s.CurrentView().KanbanTasks
	kt.TreeSelectedKey = "req:" + reqID
	_ = s.HandleKey(Key{Code: KeyEnter}, 24)
	s.ApplyRequestDetail(RequestDetail{
		RequestID: reqID, ProjectName: "Alpha", Loaded: true,
		Request: &domain.Request{
			ID: reqID, ShortID: 108, ProjectID: kanbanProjA,
			ProtocolVersion: domain.RequestProtocolTaskResult, State: "in_progress", Goal: "Inspect MVP",
		},
	})
	parentDiffAct := s.HandleKey(Key{Code: KeyRune, Rune: 'd'}, 24)
	if parentDiffAct.Kind != ActionFetchDetail || parentDiffAct.View != ViewRequestDiff || parentDiffAct.CardID != "" || parentDiffAct.DiffScope != "local" {
		t.Fatalf("tree parent Enter->'d' must delegate to server request diff (no blind first-card pick), got %+v", parentDiffAct)
	}
	// Render server multi-card unavailable note cleanly.
	s.ApplyRequestDiff(RequestDiffUpdate{
		RequestID: reqID, Scope: "local",
		Patch: domain.RequestDiffPatch{
			Available:         false,
			UnavailableReason: "task_result_select_card",
			Note:              "В task_result_v1 изменения изолированы по карточкам (#109, #110).",
		},
	})
	lines := renderRequestDiffBody(s, s.CurrentView(), 120, 20)
	joined := make([]string, len(lines))
	for i, l := range lines {
		joined[i] = l.text
	}
	body := strings.Join(joined, "\n")
	if !strings.Contains(body, "выберите конкретную карточку") || !strings.Contains(body, "#109, #110") {
		t.Fatalf("expected localized reason and note in unavailable diff body:\n%s", body)
	}
	// Render server single-card delegated header cleanly.
	s.ApplyRequestDiff(RequestDiffUpdate{
		RequestID: reqID, Scope: "local",
		Patch: domain.RequestDiffPatch{
			Available: true, CardID: card1, Scope: "local", Range: "base..head", ChangedFiles: 2, Patch: "+ok",
		},
	})
	lines = renderRequestDiffBody(s, s.CurrentView(), 120, 20)
	if len(lines) == 0 || !strings.Contains(lines[0].text, "карточка "+ShortID(card1)) {
		t.Fatalf("expected delegated single-card id in request diff header, got %+v", lines)
	}
}
