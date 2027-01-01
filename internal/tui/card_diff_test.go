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
